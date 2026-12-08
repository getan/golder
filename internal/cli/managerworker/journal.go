package managerworker

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/workerproto"
)

// Runtime producers never wait on a socket. A slow or disconnected manager
// retrieves a snapshot and the retained semantic events when it comes back.
func (w *worker) notify(_ context.Context, _ workerproto.Channel, method string, params json.RawMessage) error {
	if len(params) > 20<<10 {
		return errors.New("manager-worker: event exceeds size limit")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running && (method == "task.review" || method == "task.failed" || method == "task.blocked") {
		// Do not advertise a settled attempt until the runtime has unwound.
		// A manager may immediately dispatch a revision after seeing a review.
		w.settlement = &manager.WorkerEvent{Method: method, Params: append(json.RawMessage(nil), params...)}
		return nil
	}
	w.recordEventLocked(method, params)
	return nil
}

func (w *worker) recordEventLocked(method string, params json.RawMessage) {
	w.seq++
	event := manager.WorkerEvent{Seq: w.seq, Method: method, Params: append(json.RawMessage(nil), params...)}
	w.events = retain(w.events, event, manager.ReplayLimit)
	if method == "task.progress" {
		var req manager.ProgressRequest
		if json.Unmarshal(params, &req) == nil {
			w.progress.Merge(req.Progress)
		}
	} else {
		w.critical = retain(w.critical, event, 64)
	}
}

func retain(events []manager.WorkerEvent, event manager.WorkerEvent, limit int) []manager.WorkerEvent {
	if len(events) == limit {
		copy(events, events[1:])
		events = events[:limit-1]
	}
	return append(events, event)
}

func (w *worker) subscribe(raw json.RawMessage) (json.RawMessage, error) {
	var req manager.Subscription
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := manager.WorkerReplay{
		Subscription: manager.Subscription{TaskID: w.current.ID, Attempt: w.current.Attempt, WorkerInstance: w.current.WorkerInstance},
		Running:      w.running, LastSeq: w.seq,
	}
	if req.TaskID != out.TaskID || req.Attempt != out.Attempt || req.WorkerInstance != out.WorkerInstance {
		return json.Marshal(out)
	}
	out.Gap = len(w.events) != 0 && req.FromSeq+1 < w.events[0].Seq
	events := w.events
	if out.Gap {
		out.Progress = w.progress
		// Keep decisions, evidence and Q&A separate from high-frequency progress.
		events = append(append([]manager.WorkerEvent(nil), w.events...), w.critical...)
		sort.Slice(events, func(i, j int) bool { return events[i].Seq < events[j].Seq })
	}
	last := req.FromSeq
	for _, event := range events {
		if event.Seq <= last || out.Gap && event.Method == "task.progress" {
			continue
		}
		out.Events = append(out.Events, event)
		last = event.Seq
	}
	return json.Marshal(out)
}

func (w *worker) drainSteering() []agentcore.AgentMessage {
	var out []agentcore.AgentMessage
	for {
		select {
		case message := <-w.steering:
			out = append(out, message)
		default:
			return out
		}
	}
}
