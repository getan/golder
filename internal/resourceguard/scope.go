package resourceguard

import (
	"context"
	"crypto/rand"
	"fmt"
	"unicode"
)

// Scope identifies where a managed workload originated. It is correlation
// metadata, not authority over a process, filesystem, or tool call.
type Scope struct {
	ID             string `json:"id"`
	ParentID       string `json:"parentId,omitempty"`
	Kind           string `json:"kind"`
	TaskID         string `json:"taskId,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	WorkerInstance string `json:"workerInstance,omitempty"`
}

const (
	ScopeMain     = "main"
	ScopeSubagent = "subagent"
	ScopeSwarm    = "swarm"
)

// Validate bounds descriptive labels received across a process boundary.
// Passing validation never proves ownership or authorizes signaling.
func (s Scope) Validate() error {
	if s == (Scope{}) {
		return nil
	}
	if s.ID == "" || len(s.ID) > 128 || len(s.ParentID) > 128 || len(s.TaskID) > 256 || len(s.WorkerInstance) > 256 || s.Attempt < 0 || s.Attempt > 1_000_000 {
		return fmt.Errorf("resourceguard: invalid scope metadata")
	}
	if s.Kind != ScopeMain && s.Kind != ScopeSubagent && s.Kind != ScopeSwarm {
		return fmt.Errorf("resourceguard: invalid scope kind")
	}
	for _, label := range []string{s.ID, s.ParentID, s.TaskID, s.WorkerInstance} {
		for _, r := range label {
			if unicode.IsControl(r) {
				return fmt.Errorf("resourceguard: invalid scope metadata")
			}
		}
	}
	return nil
}

type scopeKey struct{}

// NewScope creates an opaque identity and links it to the current scope. The
// link is for accounting; ownership must be attested by the runtime separately.
func NewScope(ctx context.Context, kind string) Scope {
	s := Scope{ID: rand.Text(), Kind: kind}
	if parent, ok := ScopeFromContext(ctx); ok {
		s.ParentID = parent.ID
	}
	return s
}

func WithScope(ctx context.Context, scope Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}

func ScopeFromContext(ctx context.Context) (Scope, bool) {
	if ctx == nil {
		return Scope{}, false
	}
	s, ok := ctx.Value(scopeKey{}).(Scope)
	return s, ok && s.ID != ""
}
