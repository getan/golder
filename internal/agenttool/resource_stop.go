package agenttool

import (
	"context"
	"maps"
	"sync"

	"github.com/getan/golder/internal/agentcore"
)

type resourceStopKey struct{}

// ResourceStopLatch is an optional host-owned stop signal shared with derived
// in-process runs. It is never controlled by model-authored text.
type ResourceStopLatch struct {
	mu      sync.Mutex
	state   uint32
	details map[string]any
	done    chan struct{}
}

func (l *ResourceStopLatch) Done() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done == nil {
		l.done = make(chan struct{})
		if l.state != 0 {
			close(l.done)
		}
	}
	return l.done
}

type resourceStopNode struct {
	latch  *ResourceStopLatch
	parent *resourceStopNode
}

func resourceStopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	node, _ := ctx.Value(resourceStopKey{}).(*resourceStopNode)
	if node == nil {
		return ctx, func() {}
	}
	child, cancel := context.WithCancel(ctx)
	for n := node; n != nil; n = n.parent {
		latch := n.latch
		go func() {
			select {
			case <-latch.Done():
				cancel()
			case <-child.Done():
			}
		}()
	}
	return child, cancel
}

func WithResourceStopLatch(ctx context.Context, latch *ResourceStopLatch) context.Context {
	if latch == nil {
		return ctx
	}
	parent, _ := ctx.Value(resourceStopKey{}).(*resourceStopNode)
	return context.WithValue(ctx, resourceStopKey{}, &resourceStopNode{latch: latch, parent: parent})
}

func ResourceStopRequested(ctx context.Context) bool {
	node, _ := ctx.Value(resourceStopKey{}).(*resourceStopNode)
	for n := node; n != nil; n = n.parent {
		if n.latch.Code() != "" {
			return true
		}
	}
	return false
}

func (l *ResourceStopLatch) Code() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	switch l.state {
	case 1:
		return "resource_exceeded"
	case 2:
		return "resource_unavailable"
	case 3:
		return "cleanup_incomplete"
	default:
		return ""
	}
}

// Details returns a detached, bounded snapshot of trusted resource evidence.
func (l *ResourceStopLatch) Details() map[string]any {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.details)
}

func markResourceStop(ctx context.Context, code string) {
	recordResourceStop(ctx, code, nil)
}

func recordResourceStop(ctx context.Context, code string, details map[string]any) {
	var value uint32
	switch code {
	case "resource_exceeded":
		value = 1
	case "resource_unavailable":
		value = 2
	case "cleanup_incomplete":
		value = 3
	default:
		return
	}
	node, _ := ctx.Value(resourceStopKey{}).(*resourceStopNode)
	for n := node; n != nil; n = n.parent {
		latch := n.latch
		latch.mu.Lock()
		if value > latch.state {
			first := latch.state == 0
			latch.state = value
			latch.details = safeResourceDetails(code, details)
			if first && latch.done != nil {
				close(latch.done)
			}
		}
		latch.mu.Unlock()
	}
}

func safeResourceDetails(code string, details map[string]any) map[string]any {
	out := map[string]any{"code": code}
	for _, key := range []string{"cause", "observed_bytes", "limit_bytes", "total_bytes", "estimated", "cleanup_known", "effect_unknown", "signals_attempted", "signals_delivered"} {
		value := details[key]
		switch v := value.(type) {
		case string:
			if key == "cause" && (v == "job_memory" || v == "total_memory" || v == "system_pressure") {
				out[key] = v
			}
		case bool, int, int64, uint64, float64:
			out[key] = value
		}
	}
	return out
}

func noteResourceStop(ctx context.Context, tool agentcore.AgentTool, result agentcore.AgentToolResult, isError bool) {
	if !isError {
		return
	}
	switch tool.(type) {
	case *BashTool, *WriteStdinTool:
	default:
		return
	}
	details, ok := result.Details.(map[string]any)
	if !ok {
		return
	}
	if nested, ok := details["resource"].(map[string]any); ok {
		details = nested
	}
	code, _ := details["code"].(string)
	recordResourceStop(ctx, code, details)
}
