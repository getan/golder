// Package resourcepolicy provides lightweight, session-local host-memory
// checks for starting new sub-agents and workers. It never owns processes or
// blocks ordinary tool commands.
package resourcepolicy

import (
	"context"
	"fmt"
	"time"
)

// Pressure is an OS-reported memory-pressure signal. Unknown is not Normal.
type Pressure uint8

const (
	PressureUnknown Pressure = iota
	PressureNormal
	PressureWarning
	PressureCritical
)

func (p Pressure) String() string {
	switch p {
	case PressureNormal:
		return "normal"
	case PressureWarning:
		return "warning"
	case PressureCritical:
		return "critical"
	default:
		return "unknown"
	}
}

// Host is a point-in-time host memory observation.
type Host struct {
	Total, Available uint64
	Pressure         Pressure
	PressureKnown    bool
}

// Level classifies whether new work should start now.
type Level uint8

const (
	LevelNormal Level = iota
	LevelWarning
	LevelCritical
	LevelUnavailable
)

func (l Level) String() string {
	switch l {
	case LevelNormal:
		return "normal"
	case LevelWarning:
		return "warning"
	case LevelCritical:
		return "critical"
	default:
		return "unavailable"
	}
}

// Assessment is the result of evaluating one host sample.
type Assessment struct {
	Level  Level
	Reason string
}

// ThresholdsFor returns adaptive warning and critical available-memory floors.
// The critical floor is 1/16 of total memory, capped at 2 GiB; warning is twice
// that floor. The values are advisory guards, not process-isolation limits.
func ThresholdsFor(total uint64) (warning, critical uint64) {
	const gib = uint64(1 << 30)
	if total == 0 {
		return 0, 0
	}
	critical = min(total/16, 2*gib)
	if critical == 0 {
		critical = 1
	}
	warning = critical * 2
	if warning < critical || warning > total {
		warning = total
	}
	return warning, critical
}

// Evaluate classifies one host sample. Pressure warning is advisory; critical
// pressure or memory below the critical floor asks callers to queue new work.
func Evaluate(host Host) Assessment {
	if host.Total == 0 || host.Available > host.Total {
		return Assessment{Level: LevelUnavailable, Reason: "host memory sample is unavailable"}
	}
	warning, critical := ThresholdsFor(host.Total)
	pressureKnown := host.PressureKnown && host.Pressure >= PressureNormal && host.Pressure <= PressureCritical
	if pressureKnown && host.Pressure == PressureCritical {
		return Assessment{Level: LevelCritical, Reason: "system memory pressure is critical"}
	}
	if host.Available < critical {
		return Assessment{
			Level:  LevelCritical,
			Reason: fmt.Sprintf("available memory %s is below critical floor %s", humanBytes(host.Available), humanBytes(critical)),
		}
	}
	if !pressureKnown {
		return Assessment{Level: LevelWarning, Reason: "system memory pressure is unknown"}
	}
	if host.Pressure == PressureWarning {
		return Assessment{Level: LevelWarning, Reason: "system memory pressure is warning"}
	}
	if host.Available < warning {
		return Assessment{
			Level:  LevelWarning,
			Reason: fmt.Sprintf("available memory %s is below warning floor %s", humanBytes(host.Available), humanBytes(warning)),
		}
	}
	return Assessment{Level: LevelNormal}
}

func humanBytes(value uint64) string {
	const (
		mib = uint64(1 << 20)
		gib = uint64(1 << 30)
	)
	switch {
	case value >= gib:
		return fmt.Sprintf("%.1f GiB", float64(value)/float64(gib))
	case value >= mib:
		return fmt.Sprintf("%.0f MiB", float64(value)/float64(mib))
	default:
		return fmt.Sprintf("%d bytes", value)
	}
}

// DefaultMaxWait bounds how long a critical-memory queue may delay a spawn.
const DefaultMaxWait = 30 * time.Second

// Gate checks host memory before spawning new work. It is stateless across
// calls; concurrent callers sample independently and never share a reservation.
type Gate struct {
	Sampler      Sampler
	PollInterval time.Duration
	MaxWait      time.Duration
}

var defaultGate = &Gate{Sampler: NewSystemSampler()}

// DefaultGate returns the process-wide advisory gate.
func DefaultGate() *Gate { return defaultGate }

// NewGate builds a gate using sampler (nil uses the system sampler).
func NewGate(sampler Sampler) *Gate {
	if sampler == nil {
		sampler = NewSystemSampler()
	}
	return &Gate{Sampler: sampler}
}

// Acquire evaluates host memory for a new spawn. Normal proceeds silently;
// Warning/Unavailable reports an alert and proceeds; Critical queues until
// memory recovers, the caller cancels, or MaxWait expires. A sampling failure
// fails open with a warning so resource telemetry cannot reproduce the old
// global admission outage.
func (g *Gate) Acquire(ctx context.Context, label string, notify func(string)) error {
	if g == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if label == "" {
		label = "new work"
	}
	sampler := g.Sampler
	if sampler == nil {
		sampler = NewSystemSampler()
	}
	host, err := sampler.Host(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		emit(notify, fmt.Sprintf("resource warning: cannot sample host memory (%v); continuing %s", err, label))
		return nil
	}
	assessment := Evaluate(host)
	switch assessment.Level {
	case LevelNormal:
		return nil
	case LevelWarning, LevelUnavailable:
		emit(notify, fmt.Sprintf("resource warning: %s; continuing %s", assessment.Reason, label))
		return nil
	case LevelCritical:
		// Queue below.
	}

	poll := g.PollInterval
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	maxWait := g.MaxWait
	if maxWait <= 0 {
		maxWait = DefaultMaxWait
	}
	waitCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	emit(notify, fmt.Sprintf("resource queue: %s; queued %s for up to %s", assessment.Reason, label, maxWait))
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	lastReason := assessment.Reason
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("resourcepolicy: %s not started after %s; %s", label, maxWait, lastReason)
		case <-ticker.C:
			host, err := sampler.Host(waitCtx)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if waitCtx.Err() != nil {
					return fmt.Errorf("resourcepolicy: %s not started after %s; %s", label, maxWait, lastReason)
				}
				emit(notify, fmt.Sprintf("resource warning: host sample unavailable while queued (%v); continuing %s", err, label))
				return nil
			}
			assessment = Evaluate(host)
			if assessment.Level == LevelCritical {
				lastReason = assessment.Reason
				continue
			}
			if assessment.Level == LevelNormal {
				emit(notify, fmt.Sprintf("resource queue resumed: %s", label))
			} else {
				emit(notify, fmt.Sprintf("resource warning: %s; releasing queued %s", assessment.Reason, label))
			}
			return nil
		}
	}
}

// Acquire runs the process-wide default gate.
func Acquire(ctx context.Context, label string, notify func(string)) error {
	return defaultGate.Acquire(ctx, label, notify)
}

func emit(notify func(string), message string) {
	if notify != nil {
		notify(message)
	}
}
