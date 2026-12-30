package manager

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
)

// SwarmPlan is coordinator-authored structure shown in the Overview panel.
// It never replaces task state: status always comes from Task records.
type SwarmPlan struct {
	Goal    SwarmPlanGoal     `json:"goal,omitempty"`
	Tasks   map[string]string `json:"tasks,omitempty"`
	Threads []SwarmPlanThread `json:"threads,omitempty"`
}

type SwarmPlanGoal struct {
	Title string `json:"title,omitempty"`
	Line  string `json:"line,omitempty"`
}

type SwarmPlanThread struct {
	ID    string   `json:"id,omitempty"`
	Title string   `json:"title,omitempty"`
	Goal  string   `json:"goal,omitempty"`
	Tasks []string `json:"tasks,omitempty"`
}

type PlanStore struct {
	mu   sync.RWMutex
	path string
	plan SwarmPlan
}

func OpenPlanStore(path string) (*PlanStore, error) {
	p := &PlanStore{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &p.plan); err != nil {
			return nil, fmt.Errorf("manager: invalid plan: %w", err)
		}
	}
	return p, nil
}

func validateSwarmPlan(plan SwarmPlan) (SwarmPlan, error) {
	clean := SwarmPlan{Goal: SwarmPlanGoal{
		Title: Brief(plan.Goal.Title, 120),
		Line:  Brief(plan.Goal.Line, 400),
	}}
	if len(plan.Tasks) > 64 {
		return clean, errors.New("manager: plan has too many tasks")
	}
	if len(plan.Tasks) > 0 {
		clean.Tasks = make(map[string]string, len(plan.Tasks))
		for key, value := range plan.Tasks {
			key = Brief(key, 80)
			if key == "" {
				continue
			}
			clean.Tasks[key] = Brief(value, 400)
		}
	}
	if len(plan.Threads) > 12 {
		return clean, errors.New("manager: plan has too many threads")
	}
	for i, thread := range plan.Threads {
		id := Brief(thread.ID, 40)
		if id == "" {
			id = "t" + strconv.Itoa(i+1)
		}
		if len(thread.Tasks) > 24 {
			return clean, errors.New("manager: plan thread has too many tasks")
		}
		tasks := make([]string, 0, len(thread.Tasks))
		for _, task := range thread.Tasks {
			if task = Brief(task, 80); task != "" {
				tasks = append(tasks, task)
			}
		}
		clean.Threads = append(clean.Threads, SwarmPlanThread{
			ID: id, Title: Brief(thread.Title, 120), Goal: Brief(thread.Goal, 400),
			Tasks: tasks,
		})
	}
	return clean, nil
}

func (p *PlanStore) get() SwarmPlan {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := p.plan
	if out.Tasks != nil {
		out.Tasks = make(map[string]string, len(p.plan.Tasks))
		for k, v := range p.plan.Tasks {
			out.Tasks[k] = v
		}
	}
	out.Threads = make([]SwarmPlanThread, len(p.plan.Threads))
	for i, thread := range p.plan.Threads {
		thread.Tasks = append([]string(nil), thread.Tasks...)
		out.Threads[i] = thread
	}
	return out
}

func (p *PlanStore) set(plan SwarmPlan) error {
	clean, err := validateSwarmPlan(plan)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := writeJSONAtomic(p.path, clean); err != nil {
		return err
	}
	p.plan = clean
	return nil
}
