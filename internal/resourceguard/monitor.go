package resourceguard

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// Event records the observation that selected one managed workload for a stop.
// It is evidence, not authority to signal arbitrary PIDs or replay a command.
type Event struct {
	ID        string
	Cause     Cause
	Bytes     uint64
	Limit     uint64
	Total     uint64
	Estimated bool
}

type monitoredJob struct {
	id       string
	parent   string
	depth    int
	scope    Scope
	owner    Identity
	tree     *Tree
	stop     func(Event)
	stopping bool
}

// Monitor correlates process samples with trusted, registered roots. The stop
// callback must only signal the already-owned work and must revalidate process
// identities at the OS boundary. Check never grants execution permission.
type Monitor struct {
	limits      Limits
	sampler     Sampler
	admission   *Admission
	checkMu     sync.Mutex
	recovery    int                          // protected by checkMu
	ownerMemory bool                         // protected by checkMu
	policy      func(uint64) (Limits, error) // protected by checkMu
	mu          sync.Mutex
	jobs        map[string]*monitoredJob
	running     bool
	interval    time.Duration
	last        Status
}

// Status is an observational snapshot, not a grant to launch or signal work.
// Monitoring is false when the sampling loop is not running; an old successful
// sample must never be displayed as active protection.
type Status struct {
	ProtocolVersion       int
	Limits                Limits
	Monitoring            bool
	Healthy               bool
	Ready                 bool
	ObservedAt            time.Time
	Decision              Decision
	Jobs                  []Usage
	OwnerBytes            uint64
	OwnerCount            int
	OwnersKnown           bool
	Error                 string
	PolicyError           string
	PolicyPending         bool
	PolicyReloadSupported bool
	RequestedLimits       *Limits
	Active                int
	Waiting               int
}

func NewMonitor(l Limits, sampler Sampler) (*Monitor, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	if sampler == nil {
		return nil, fmt.Errorf("resourceguard: sampler unavailable")
	}
	a := NewAdmission(l.MaxJobs)
	a.SetPaused(true) // no admission before the first usable observation
	return &Monitor{limits: l, sampler: sampler, admission: a, jobs: make(map[string]*monitoredJob)}, nil
}

// Acquire waits for an admission slot. The lease must remain held until the
// associated workload's cleanup is confirmed, not merely until bash yields.
func (m *Monitor) Acquire(ctx context.Context) (*Lease, error) {
	return m.admission.Acquire(ctx)
}

// EnableOwnerAccounting includes each authenticated launching process once in
// the global budget while it has active work. It does not make that process a
// signal target or attribute its shared heap to an individual subagent.
func (m *Monitor) EnableOwnerAccounting() error {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.jobs) != 0 {
		return fmt.Errorf("resourceguard: owner accounting must be configured before work starts")
	}
	m.ownerMemory = true
	return nil
}

// SetPolicySource installs a trusted per-user loader before monitoring starts.
// Policy changes drain active work before being applied; malformed changes
// pause new admission while the last known policy still protects active work.
func (m *Monitor) SetPolicySource(load func(uint64) (Limits, error)) error {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if load == nil || m.running || len(m.jobs) != 0 {
		return fmt.Errorf("resourceguard: policy source must be configured before monitoring")
	}
	m.policy = load
	return nil
}

func (m *Monitor) Status() Status {
	m.mu.Lock()
	status := m.last
	status.Limits = m.limits
	status.Monitoring = m.running
	status.PolicyReloadSupported = m.policy != nil
	maxAge := max(2*m.interval, time.Second)
	status.Healthy = status.Monitoring && !status.ObservedAt.IsZero() && time.Since(status.ObservedAt) <= maxAge && !status.Decision.Unknown && status.Error == "" && status.PolicyError == ""
	status.Ready = status.Healthy && !status.Decision.BlockNew
	status.Decision.Warnings = append([]string(nil), status.Decision.Warnings...)
	status.Jobs = slices.Clone(status.Jobs)
	if status.RequestedLimits != nil {
		requested := *status.RequestedLimits
		status.RequestedLimits = &requested
	}
	m.mu.Unlock()
	status.Active, status.Waiting = m.admission.Counts()
	return status
}

// Run samples until cancellation. Any unavailable sample keeps admission
// paused; stopping this loop also pauses it so stale measurements cannot admit
// new work. A host must keep this loop alive independently of model behavior.
func (m *Monitor) Run(ctx context.Context, interval time.Duration, report func(Decision, error)) error {
	if interval <= 0 {
		return fmt.Errorf("resourceguard: sampling interval must be positive")
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return fmt.Errorf("resourceguard: monitor is already running")
	}
	m.running = true
	m.interval = interval
	m.mu.Unlock()
	defer func() {
		m.checkMu.Lock()
		m.pauseForRecovery()
		m.checkMu.Unlock()
		m.mu.Lock()
		m.running = false
		m.mu.Unlock()
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		decision, err := m.Check(ctx)
		if report != nil {
			report(decision, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Register records a root supplied by trusted launch code. It does not infer
// ownership from a PID, command name, or model-provided argument.
func (m *Monitor) Register(id string, root Process, stop func(Event)) error {
	return m.register(id, "", root, Scope{}, Identity{}, stop)
}

// RegisterScoped adds descriptive metadata without changing ownership checks.
func (m *Monitor) RegisterScoped(id string, root Process, scope Scope, stop func(Event)) error {
	return m.register(id, "", root, scope, Identity{}, stop)
}

// RegisterOwnedScoped associates a scope with an already authenticated owner.
// Scope labels alone are never enough to combine or control another owner.
func (m *Monitor) RegisterOwnedScoped(id string, root Process, scope Scope, owner Identity, stop func(Event)) error {
	if owner.PID <= 1 || owner.Start == 0 {
		return fmt.Errorf("resourceguard: invalid authenticated owner")
	}
	return m.register(id, "", root, scope, owner, stop)
}

// RegisterChild links a nested, runtime-attested workload to its owner. Each
// sample must still prove the child root belongs to the parent's observed tree.
func (m *Monitor) RegisterChild(id, parent string, root Process, stop func(Event)) error {
	if parent == "" {
		return fmt.Errorf("resourceguard: parent identity is required")
	}
	return m.register(id, parent, root, Scope{}, Identity{}, stop)
}

func (m *Monitor) register(id, parent string, root Process, scope Scope, owner Identity, stop func(Event)) error {
	if id == "" || stop == nil {
		return fmt.Errorf("resourceguard: work identity and stop handler are required")
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	tree, err := NewTree(root.Identity, root.Group)
	if err != nil {
		return err
	}
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.jobs[id]; exists {
		return fmt.Errorf("resourceguard: work identity is already registered")
	}
	depth := 0
	if parent != "" {
		p := m.jobs[parent]
		if p == nil || p.depth >= 31 {
			return fmt.Errorf("resourceguard: invalid parent workload")
		}
		for ancestor := p; ancestor != nil; ancestor = m.jobs[ancestor.parent] {
			if ancestor.tree.root == root.Identity {
				return fmt.Errorf("resourceguard: child root duplicates an ancestor")
			}
		}
		depth = p.depth + 1
	}
	m.jobs[id] = &monitoredJob{id: id, parent: parent, depth: depth, scope: scope, owner: owner, tree: tree, stop: stop}
	return nil
}

// ConfirmStopped removes work only after a fresh complete process observation
// contains none of its known identities. This is still sampled coverage: it
// cannot prove a process detached before it was observed never existed.
func (m *Monitor) ConfirmStopped(ctx context.Context, id string) (bool, error) {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return false, fmt.Errorf("resourceguard: work identity not registered")
	}
	m.mu.Lock()
	for _, child := range m.jobs {
		if child.parent == id {
			m.mu.Unlock()
			return false, fmt.Errorf("resourceguard: child workload cleanup is unconfirmed")
		}
	}
	m.mu.Unlock()
	processes, err := m.sampler.Processes(ctx)
	if err != nil {
		m.pauseForRecovery()
		return false, fmt.Errorf("resourceguard: cleanup observation unavailable: %w", err)
	}
	owned, err := observeVerified(ctx, m.sampler, j.tree, processes)
	if err != nil {
		m.pauseForRecovery()
		return false, err
	}
	if len(owned) > 0 {
		return false, nil
	}
	m.mu.Lock()
	delete(m.jobs, id)
	m.mu.Unlock()
	return true, nil
}

// StopKnown stops only identities already attested to this workload. The
// workload remains registered until ConfirmStopped independently verifies the
// sampled cleanup; an unknown result must retain its admission reservation.
func (m *Monitor) StopKnown(ctx context.Context, id string, signaler Signaler, grace time.Duration) CleanupResult {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return CleanupResult{Unknown: true, Estimated: true, Errors: []string{"resourceguard: work identity not registered"}}
	}
	return StopKnown(ctx, j.tree, m.sampler, signaler, grace)
}

// Check takes one sample and proposes at most one stop. It serializes samples
// so concurrent observers cannot deliver duplicate stop requests for a job.
func (m *Monitor) Check(ctx context.Context) (decision Decision, observationErr error) {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	var observed []Usage
	var ownerBytes uint64
	var ownerCount int
	var policyErr error
	var policyPending bool
	var requested *Limits
	ownersKnown := m.ownerMemory
	defer func() {
		m.mu.Lock()
		m.last.ObservedAt = time.Now()
		m.last.Decision = decision
		m.last.Decision.Warnings = append([]string(nil), decision.Warnings...)
		m.last.Jobs = slices.Clone(observed)
		m.last.OwnerBytes, m.last.OwnerCount, m.last.OwnersKnown = ownerBytes, ownerCount, ownersKnown
		m.last.PolicyError = ""
		if policyErr != nil {
			m.last.PolicyError = policyErr.Error()
		}
		m.last.PolicyPending, m.last.RequestedLimits = policyPending, requested
		m.last.Error = ""
		if observationErr != nil {
			m.last.Error = observationErr.Error()
		}
		m.mu.Unlock()
	}()
	host, err := m.sampler.Host(ctx)
	if err != nil || host.Total == 0 || host.Available > host.Total {
		m.pauseForRecovery()
		return Decision{BlockNew: true, Unknown: true}, fmt.Errorf("resourceguard: host observation unavailable: %v", err)
	}
	if !host.PressureKnown {
		m.pauseForRecovery()
		return Decision{BlockNew: true, Unknown: true}, fmt.Errorf("resourceguard: host pressure capability unavailable")
	}
	if m.policy != nil {
		var desired Limits
		desired, policyErr = m.policy(host.Total)
		if policyErr == nil {
			policyErr = desired.Validate()
		}
		if policyErr != nil {
			m.admission.rejectWaiters(fmt.Errorf("resourceguard: policy unavailable; command not started: %w", policyErr))
		} else if desired != m.limits {
			requested = &desired
			if m.admission.reconfigureWhenIdle(desired.MaxJobs) {
				m.mu.Lock()
				m.limits = desired
				m.mu.Unlock()
				m.recovery = 2
				requested = nil
			} else {
				policyPending = true
			}
		}
	}
	m.mu.Lock()
	jobs := make([]*monitoredJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
	}
	m.mu.Unlock()
	var processes []Process
	if len(jobs) > 0 {
		processes, err = m.sampler.Processes(ctx)
		if err != nil {
			m.pauseForRecovery()
			return Decision{BlockNew: true, Unknown: true}, fmt.Errorf("resourceguard: process observation unavailable: %w", err)
		}
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].depth != jobs[j].depth {
			return jobs[i].depth < jobs[j].depth
		}
		return jobs[i].id < jobs[j].id
	})
	sample := Sample{HostKnown: true, Available: host.Available, Pressure: host.Pressure}
	byID := make(map[string]*monitoredJob, len(jobs))
	for _, j := range jobs {
		byID[j.id] = j
	}
	claimed := make(map[Identity]*monitoredJob)
	members := make(map[string]map[Identity]bool)
	type memory struct {
		bytes uint64
		known bool
	}
	measurements := make(map[Identity]memory)
	for _, j := range jobs {
		owned, observeErr := observeVerified(ctx, m.sampler, j.tree, processes)
		usage := Usage{ID: j.id, Scope: j.scope, Depth: j.depth, Known: observeErr == nil && len(owned) > 0, Owned: !j.stopping}
		members[j.id] = make(map[Identity]bool, len(owned))
		if j.parent != "" && !members[j.parent][j.tree.root] {
			m.pauseForRecovery()
			return Decision{BlockNew: true, Unknown: true}, fmt.Errorf("resourceguard: child root is not in its parent's observed tree")
		}
		for _, p := range owned {
			members[j.id][p.Identity] = true
			if owner := claimed[p.Identity]; owner != nil && !ancestorOf(byID, owner.id, j.id) {
				m.pauseForRecovery()
				return Decision{BlockNew: true, Unknown: true}, fmt.Errorf("resourceguard: overlapping workload identities")
			}
			claimed[p.Identity] = j
			value, ok := measurements[p.Identity]
			if !ok {
				bytes, err := m.sampler.Resident(ctx, p.Identity)
				value = memory{bytes: bytes, known: err == nil && bytes > 0}
				measurements[p.Identity] = value
			}
			if !value.known {
				usage.Known = false
				continue
			}
			usage.Bytes = addSaturating(usage.Bytes, value.bytes)
		}
		sample.Jobs = append(sample.Jobs, usage)
	}
	if m.ownerMemory {
		owners := make(map[Identity]bool)
		for _, job := range jobs {
			if job.owner.PID <= 1 || job.owner.Start == 0 {
				ownersKnown = false
				sample.TotalIncomplete = true
				continue
			}
			if owners[job.owner] {
				continue
			}
			owners[job.owner] = true
			ownerCount++
			value, ok := measurements[job.owner]
			if !ok {
				bytes, err := m.sampler.Resident(ctx, job.owner)
				value = memory{bytes: bytes, known: err == nil && bytes > 0}
				measurements[job.owner] = value
			}
			if !value.known {
				ownersKnown = false
				sample.TotalIncomplete = true
			} else {
				ownerBytes = addSaturating(ownerBytes, value.bytes)
			}
		}
	}
	var unique uint64
	exclusive := make(map[string]uint64, len(jobs))
	for id, value := range measurements {
		if !value.known {
			sample.TotalIncomplete = true
			continue
		}
		unique = addSaturating(unique, value.bytes)
		owner := claimed[id]
		if owner != nil {
			exclusive[owner.id] = addSaturating(exclusive[owner.id], value.bytes)
		}
	}
	for _, usage := range sample.Jobs {
		if !usage.Known {
			sample.TotalIncomplete = true
		}
	}
	for i := range sample.Jobs {
		sample.Jobs[i].Exclusive = exclusive[sample.Jobs[i].ID]
		sample.Jobs[i].ExclusiveKnown = !sample.TotalIncomplete
	}
	scopeStop, scopeBytes := evaluateScopes(m.limits, jobs, sample.Jobs)
	sample.UniqueTotal = &unique
	observed = sample.Jobs
	d := Evaluate(m.limits, sample)
	if scopeStop != "" && d.Cause != CauseSystemPressure && d.Cause != CauseJobMemory {
		d.BlockNew, d.StopID, d.Cause = true, scopeStop, CauseJobMemory
	}
	if policyErr != nil || policyPending {
		d.BlockNew = true
	}
	for _, j := range jobs {
		if j.stopping {
			d.BlockNew = true
		}
	}
	if d.BlockNew {
		m.recovery = 2
	} else if m.recovery > 0 {
		m.recovery--
		d.BlockNew = m.recovery > 0
	}
	m.admission.SetPaused(d.BlockNew)
	var target *monitoredJob
	var event Event
	if d.StopID != "" {
		m.mu.Lock()
		if j := m.jobs[d.StopID]; j != nil && !j.stopping {
			j.stopping = true
			target = j
			for _, u := range sample.Jobs {
				if u.ID == j.id {
					limit := m.limits.JobHard
					if d.Cause == CauseTotalMemory {
						limit = m.limits.TotalHard
					} else if d.Cause == CauseSystemPressure {
						limit = 0 // host pressure is not a byte threshold
					}
					bytes := u.Bytes
					if d.Cause == CauseJobMemory && j.id == scopeStop && scopeBytes > bytes {
						bytes = scopeBytes
					}
					event = Event{ID: j.id, Cause: d.Cause, Bytes: bytes, Limit: limit, Total: d.Total, Estimated: true}
					break
				}
			}
		}
		m.mu.Unlock()
	}
	if target != nil {
		// The registered owner must implement this as a bounded, nonblocking
		// signal to its own cleanup path, not as an arbitrary PID operation.
		target.stop(event)
	}
	return d, nil
}

func ancestorOf(jobs map[string]*monitoredJob, parent, child string) bool {
	for node := jobs[child]; node != nil && node.parent != ""; node = jobs[node.parent] {
		if node.parent == parent {
			return true
		}
	}
	return false
}

type scopeOwnerKey struct {
	owner Identity
	id    string
}

type scopeUsage struct {
	bytes   uint64
	known   bool
	largest Usage
}

// evaluateScopes counts sibling commands in one authenticated owner's scope.
// Cross-owner label collisions and nested process trees are never combined.
func evaluateScopes(limits Limits, jobs []*monitoredJob, usages []Usage) (string, uint64) {
	groups := make(map[scopeOwnerKey]scopeUsage)
	for i, job := range jobs {
		if job.parent != "" || job.scope.ID == "" || job.owner.PID <= 1 || job.owner.Start == 0 {
			continue
		}
		key := scopeOwnerKey{owner: job.owner, id: job.scope.ID}
		group, ok := groups[key]
		if !ok {
			group.known = true
		}
		usage := usages[i]
		group.known = group.known && usage.Known
		group.bytes = addSaturating(group.bytes, usage.Bytes)
		if usage.Known && usage.Owned && largerContribution(usage, group.largest) {
			group.largest = usage
		}
		groups[key] = group
	}
	var selected string
	var selectedBytes uint64
	for i, job := range jobs {
		key := scopeOwnerKey{owner: job.owner, id: job.scope.ID}
		group, ok := groups[key]
		if !ok || job.parent != "" {
			continue
		}
		usages[i].ScopeBytes, usages[i].ScopeKnown = group.bytes, group.known
		if group.known && group.bytes >= limits.JobHard && group.largest.ID != "" &&
			(group.bytes > selectedBytes || group.bytes == selectedBytes && (selected == "" || group.largest.ID < selected)) {
			selected, selectedBytes = group.largest.ID, group.bytes
		}
	}
	return selected, selectedBytes
}

// pauseForRecovery requires checkMu and restarts the healthy-sample hysteresis.
func (m *Monitor) pauseForRecovery() {
	m.recovery = 2
	m.admission.SetPaused(true)
}
