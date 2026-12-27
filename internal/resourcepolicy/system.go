package resourcepolicy

import (
	"context"
	"fmt"

	"github.com/shirou/gopsutil/v4/mem"
)

// Sampler observes host memory and pressure without process enumeration.
type Sampler interface {
	Host(context.Context) (Host, error)
}

type systemSampler struct{}

// NewSystemSampler returns the platform memory sampler.
func NewSystemSampler() Sampler { return systemSampler{} }

func (systemSampler) Host(ctx context.Context) (Host, error) {
	stats, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil || stats == nil || stats.Total == 0 || stats.Available > stats.Total {
		return Host{}, fmt.Errorf("resourcepolicy: host memory unavailable: %v", err)
	}
	pressure, known := systemPressure()
	return Host{Total: stats.Total, Available: stats.Available, Pressure: pressure, PressureKnown: known}, nil
}
