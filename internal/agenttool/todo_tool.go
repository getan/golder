// This file implements the todo tool (US-011, #127): a structured task list the
// model uses to plan and track multi-step work, with progress visible to the
// user. Unlike the file tools this one is stateful — the written list lives in a
// per-session TodoStore the tool holds, so a later write replaces the plan and
// the REPL can render the current progress after each update.
//
// pi itself has no such tool; this mirrors Claude Code's TodoWrite: the model
// submits the WHOLE list each call (not incremental edits), each item carries a
// content string and a status of pending | in_progress | completed.
package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/getan/golder/internal/agentcore"
)

// TodoStatus is the lifecycle state of a single todo item.
type TodoStatus string

const (
	// TodoPending is a task not yet started.
	TodoPending TodoStatus = "pending"
	// TodoInProgress is the task currently being worked on.
	TodoInProgress TodoStatus = "in_progress"
	// TodoCompleted is a finished task.
	TodoCompleted TodoStatus = "completed"
)

// validTodoStatus reports whether s is one of the three accepted statuses.
func validTodoStatus(s TodoStatus) bool {
	switch s {
	case TodoPending, TodoInProgress, TodoCompleted:
		return true
	default:
		return false
	}
}

// normalizeTodoStatus fills in an omitted status as pending. The schema does
// not require `status` (a model submitting a fresh list routinely leaves it off
// the not-yet-started entries, and a schema rejection for a field the tool can
// infer costs a whole round trip), so the decoder's zero value has to mean
// pending rather than "invalid". An explicitly wrong value is still an error:
// inferring intent from "done" or "in-progress" would be guessing, while an
// absent field has exactly one sensible reading.
func normalizeTodoStatus(s TodoStatus) TodoStatus {
	if strings.TrimSpace(string(s)) == "" {
		return TodoPending
	}
	return s
}

// TodoItem is one entry in the task list.
type TodoItem struct {
	// Content is the human-readable task description.
	Content string `json:"content"`
	// Status is the item's lifecycle state. An omitted status means pending —
	// see normalizeTodoStatus.
	Status TodoStatus `json:"status"`
}

// TodoStore holds the current task list for a session. It is safe for concurrent
// use so the tool (which may run in a batch) and the REPL renderer can touch it
// without racing. A single store is shared for a session's lifetime.
type TodoStore struct {
	mu    sync.RWMutex
	items []TodoItem
	// rev increments on every accepted write. A run compares the revision at
	// its start with the live one to tell "a plan for this work" from a stale
	// list left over from an earlier request in the same session.
	rev uint64
}

// NewTodoStore returns an empty store.
func NewTodoStore() *TodoStore { return &TodoStore{} }

// Set replaces the whole list with items (a copy, so the caller's slice can be
// reused).
func (s *TodoStore) Set(items []TodoItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items[:0:0], items...)
	s.rev++
}

// Snapshot returns a copy of the current list, safe to read without holding the
// lock.
func (s *TodoStore) Snapshot() []TodoItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]TodoItem(nil), s.items...)
}

// Revision returns a monotonic counter of accepted list writes.
func (s *TodoStore) Revision() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rev
}

// HasOpenTodos reports whether any item is not completed. An empty list means
// there is no declared work, so it is not open: the todo tool is a plan the
// model opted into, and a plan it never wrote cannot describe unfinished work.
func HasOpenTodos(items []TodoItem) bool {
	for _, it := range items {
		if it.Status != TodoCompleted {
			return true
		}
	}
	return false
}

// TodoTool is the stateful todo-list tool. It writes the submitted list into
// Store, replacing any previous list, and returns a rendered progress view.
type TodoTool struct {
	// Store holds the session task list. Must be non-nil; NewTodoStore builds one.
	Store *TodoStore
}

// todoToolArgs is the decoded argument shape: the full task list to store.
type todoToolArgs struct {
	Todos []TodoItem `json:"todos"`
}

// Name implements AgentTool.
func (t *TodoTool) Name() string { return "todo" }

// Description implements AgentTool.
//
// The opening clause is load-bearing, not decoration: the schema alone leaves
// the model free to narrate first and call todo later, and the system prompt's
// plan guide used to invite exactly that. Tool descriptions sit closer to the
// decision than a distant paragraph, so the multi-step plan rule and the
// one-shot exception are stated here too.
func (t *TodoTool) Description() string {
	return "Plan multi-step work with todo as the FIRST tool call of the task, in the same message " +
		"as the one- or two-sentence plan. A simple one-shot lookup or single-step action " +
		"does not need todo; call the needed tool directly, and if more work appears, " +
		"create the todo list before continuing. Submit the ENTIRE list every call; it replaces " +
		"the previous list. Each item has a content string and a status of pending, " +
		"in_progress, or completed; an item with no status is taken as pending. Keep " +
		"exactly one item in_progress at a time and mark items completed as soon as they " +
		"are done. If no tools are needed, answer directly without calling todo."
}

// Schema implements AgentTool.
func (t *TodoTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "todos": {
      "type": "array",
      "description": "The full task list, replacing any previous list.",
      "items": {
        "type": "object",
        "properties": {
          "content": {"type": "string", "description": "Task description."},
          "status":  {"type": "string", "enum": ["pending", "in_progress", "completed"], "description": "Task lifecycle state. Omit for pending."}
        },
        "required": ["content"],
        "additionalProperties": false
      }
    }
  },
  "required": ["todos"],
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Updating the shared list mutates session
// state → sequential so a batch cannot interleave two list writes.
func (t *TodoTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// Execute implements AgentTool. It validates every item's status, stores the
// list, and returns the rendered progress as the result content. Invalid input
// degrades to an error result (matching the file tools) rather than a Go error.
func (t *TodoTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[todoToolArgs](args, "todo")
	if bad != nil {
		return *bad, nil
	}
	for i, it := range a.Todos {
		if strings.TrimSpace(it.Content) == "" {
			return errorResult(fmt.Sprintf("todo: item %d has empty content", i+1)), nil
		}
		status := normalizeTodoStatus(it.Status)
		if !validTodoStatus(status) {
			return errorResult(fmt.Sprintf("todo: item %d has invalid status %q (want pending|in_progress|completed)", i+1, it.Status)), nil
		}
		a.Todos[i].Status = status
	}

	if t.Store == nil {
		t.Store = NewTodoStore()
	}
	t.Store.Set(a.Todos)

	rendered := RenderTodoList(a.Todos)
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(rendered)},
		Details: map[string]any{"todos": a.Todos},
	}, nil
}

// RenderTodoList renders items as a checkbox progress block, one line per task,
// with a trailing summary count. An empty list renders as a single "(no tasks)"
// line so an intentional clear is still visible. The marks are: [ ] pending,
// [~] in_progress, [x] completed.
func RenderTodoList(items []TodoItem) string {
	if len(items) == 0 {
		return "Todos: (no tasks)"
	}
	var b strings.Builder
	done := 0
	b.WriteString("Todos:")
	for _, it := range items {
		mark := " "
		switch it.Status {
		case TodoInProgress:
			mark = "~"
		case TodoCompleted:
			mark = "x"
			done++
		}
		fmt.Fprintf(&b, "\n  [%s] %s", mark, it.Content)
	}
	fmt.Fprintf(&b, "\n(%d/%d completed)", done, len(items))
	return b.String()
}
