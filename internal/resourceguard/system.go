package resourceguard

import (
	"context"
	"fmt"

	"github.com/shirou/gopsutil/v4/mem"
)

// Host is a platform observation. Available is an estimate, not a reservation.
type Host struct {
	Total, Available uint64
	Pressure         Pressure
	PressureKnown    bool
}

// Sampler observes only process metadata and memory, never arguments or env.
// Implementations must reject PID reuse rather than sampling a different task.
type Sampler interface {
	Processes(context.Context) ([]Process, error)
	// Lookup reports whether a specific PID is currently observable. A denied
	// lookup must return an error, never a false "not running" result.
	Lookup(context.Context, int) (Process, bool, error)
	Resident(context.Context, Identity) (uint64, error)
	Host(context.Context) (Host, error)
}

type systemSampler struct{}

func NewSystemSampler() Sampler { return systemSampler{} }

func (systemSampler) Host(ctx context.Context) (Host, error) {
	stats, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil || stats == nil || stats.Total == 0 || stats.Available > stats.Total {
		return Host{}, fmt.Errorf("resourceguard: host memory unavailable: %v", err)
	}
	pressure, known := systemPressure()
	return Host{Total: stats.Total, Available: stats.Available, Pressure: pressure, PressureKnown: known}, nil
}
