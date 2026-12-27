// Package resourceguard contains the resource-admission and protection policy
// shared by managed work. A decision never authorizes a command or a signal;
// callers must separately establish execution authority and process ownership.
package resourceguard

import (
	"fmt"
	"math"
	"sort"
)

// Limits are byte budgets for a measured workload and all workloads together.
// They are conservative policy thresholds, not a claim of kernel isolation.
type Limits struct {
	JobSoft, JobHard     uint64
	TotalSoft, TotalHard uint64
	Reserve              uint64
	MaxJobs              int
}

// Validate rejects an accidental unlimited or internally inconsistent policy.
func (l Limits) Validate() error {
	if l.JobSoft == 0 || l.JobHard < l.JobSoft || l.TotalSoft == 0 || l.TotalHard < l.TotalSoft ||
		l.JobHard > l.TotalHard || l.Reserve == 0 || l.MaxJobs < 1 {
		return fmt.Errorf("resourceguard: invalid limits: %+v", l)
	}
	return nil
}

// DefaultLimits scales the conservative initial policy down on smaller hosts.
// An unknown host size is an error, never a reason to remove the budget.
func DefaultLimits(total uint64) (Limits, error) {
	if total < 16 {
		return Limits{}, fmt.Errorf("resourceguard: host memory size unavailable")
	}
	const gib = uint64(1 << 30)
	reserve := min(total/4, 4*gib)
	totalHard := min(total-reserve, 5*gib, total/2)
	jobHard := min(totalHard, 5*gib/2, total/4)
	l := Limits{
		JobSoft: jobHard * 3 / 5, JobHard: jobHard,
		TotalSoft: totalHard * 4 / 5, TotalHard: totalHard,
		Reserve: reserve, MaxJobs: 2,
	}
	return l, l.Validate()
}

// Pressure is a host-reported pressure signal. Unknown is not Normal.
type Pressure uint8

const (
	PressureUnknown Pressure = iota
	PressureNormal
	PressureWarning
	PressureCritical
)

// Cause names the observation that triggered a proposed stop.
type Cause string

const (
	CauseJobMemory      Cause = "job_memory"
	CauseTotalMemory    Cause = "total_memory"
	CauseSystemPressure Cause = "system_pressure"
)

// Usage is a snapshot of one workload. Owned is a trusted runtime fact, never
// a value supplied by a model or inferred from a command or process name.
type Usage struct {
	ID             string
	Scope          Scope
	Bytes          uint64
	ScopeBytes     uint64
	ScopeKnown     bool
	Exclusive      uint64
	ExclusiveKnown bool
	Depth          int
	Known          bool
	Owned          bool
}

// Sample is one observation. HostKnown says Available and Pressure are usable;
// individual workload measurements can still be unavailable.
type Sample struct {
	HostKnown bool
	Available uint64
	Pressure  Pressure
	Jobs      []Usage
	// UniqueTotal, when supplied, counts overlapping nested scopes only once.
	// TotalIncomplete prevents a partial total from triggering a total stop.
	UniqueTotal     *uint64
	TotalIncomplete bool
}

// Decision is policy advice. StopID must be revalidated by the owner before
// signaling a process, including checking its OS identity against PID reuse.
type Decision struct {
	BlockNew bool
	Unknown  bool
	StopID   string
	Cause    Cause
	Total    uint64
	Warnings []string
}

// Evaluate evaluates one bounded snapshot. A missing or ambiguous identity
// blocks admission but never authorizes a guess about which process to stop.
func Evaluate(l Limits, s Sample) Decision {
	unknown := !s.HostKnown || s.Pressure == PressureUnknown || s.Pressure > PressureCritical
	unknown = unknown || s.TotalIncomplete
	d := Decision{BlockNew: unknown, Unknown: unknown}
	if l.Validate() != nil {
		d.BlockNew, d.Unknown = true, true
		return d
	}
	seen := make(map[string]bool, len(s.Jobs))
	var largest, largestHard Usage
	for _, j := range s.Jobs {
		if j.ID == "" || seen[j.ID] {
			d.BlockNew, d.Unknown, d.StopID, d.Cause = true, true, "", ""
			return d
		}
		seen[j.ID] = true
		if !j.Known {
			d.BlockNew, d.Unknown = true, true
			continue
		}
		d.Total = addSaturating(d.Total, j.Bytes)
		if j.Bytes >= l.JobSoft {
			d.Warnings = append(d.Warnings, j.ID)
		}
		if j.Owned && largerContribution(j, largest) {
			largest = j
		}
		if j.Owned && j.Bytes >= l.JobHard && deeperUsage(j, largestHard) {
			largestHard = j
		}
	}
	if s.UniqueTotal != nil {
		d.Total = *s.UniqueTotal
	}
	sort.Strings(d.Warnings)
	if s.HostKnown && (s.Available < l.Reserve || s.Pressure >= PressureWarning) {
		d.BlockNew = true
	}
	if !s.TotalIncomplete && d.Total >= l.TotalSoft {
		d.BlockNew = true
	}
	switch {
	case s.HostKnown && s.Pressure == PressureCritical && largest.ID != "":
		d.BlockNew, d.StopID, d.Cause = true, largest.ID, CauseSystemPressure
	case largestHard.ID != "":
		d.BlockNew, d.StopID, d.Cause = true, largestHard.ID, CauseJobMemory
	case !s.TotalIncomplete && d.Total >= l.TotalHard && largest.ID != "":
		d.BlockNew, d.StopID, d.Cause = true, largest.ID, CauseTotalMemory
	case !s.TotalIncomplete && d.Total >= l.TotalHard:
		d.BlockNew = true
	}
	return d
}

func contribution(u Usage) uint64 {
	if u.ExclusiveKnown {
		return u.Exclusive
	}
	return u.Bytes
}

func largerContribution(a, b Usage) bool {
	return b.ID == "" || contribution(a) > contribution(b) ||
		(contribution(a) == contribution(b) && (a.Depth > b.Depth || a.Depth == b.Depth && a.ID < b.ID))
}

func deeperUsage(a, b Usage) bool {
	return b.ID == "" || a.Depth > b.Depth ||
		(a.Depth == b.Depth && (a.Bytes > b.Bytes || a.Bytes == b.Bytes && a.ID < b.ID))
}

func addSaturating(a, b uint64) uint64 {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}
