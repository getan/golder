package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/resourcepolicy"
)

type scriptedResourceSampler struct {
	mu    sync.Mutex
	hosts []resourcepolicy.Host
	calls int
}

func (s *scriptedResourceSampler) Host(context.Context) (resourcepolicy.Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	s.calls++
	if idx >= len(s.hosts) {
		idx = len(s.hosts) - 1
	}
	return s.hosts[idx], nil
}

func (s *scriptedResourceSampler) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestSubAgentResourceGateWarnsAndContinues(t *testing.T) {
	const gib = uint64(1 << 30)
	sampler := &scriptedResourceSampler{hosts: []resourcepolicy.Host{{
		Total: 16 * gib, Available: 1536 << 20, Pressure: resourcepolicy.PressureWarning, PressureKnown: true,
	}}}
	tool := &SubAgentTool{spec: SubAgentSpec{Name: "researcher", ResourceGate: &resourcepolicy.Gate{Sampler: sampler}}}
	updates := 0
	err := tool.waitForResource(t.Context(), "inspect repository", func(agentcore.AgentToolResult) { updates++ })
	if err != nil || sampler.count() != 1 || updates != 1 {
		t.Fatalf("err=%v samples=%d updates=%d", err, sampler.count(), updates)
	}
}

func TestSubAgentResourceGateQueuesUntilRecovery(t *testing.T) {
	const gib = uint64(1 << 30)
	critical := resourcepolicy.Host{Total: 16 * gib, Available: 512 << 20, Pressure: resourcepolicy.PressureCritical, PressureKnown: true}
	normal := resourcepolicy.Host{Total: 16 * gib, Available: 8 * gib, Pressure: resourcepolicy.PressureNormal, PressureKnown: true}
	sampler := &scriptedResourceSampler{hosts: []resourcepolicy.Host{critical, critical, normal}}
	gate := &resourcepolicy.Gate{Sampler: sampler, PollInterval: time.Millisecond, MaxWait: time.Second}
	tool := &SubAgentTool{spec: SubAgentSpec{Name: "coder", ResourceGate: gate}}
	updates := 0
	if err := tool.waitForResource(t.Context(), "fix bug", func(agentcore.AgentToolResult) { updates++ }); err != nil {
		t.Fatal(err)
	}
	if sampler.count() != 3 || updates != 2 {
		t.Fatalf("samples=%d updates=%d", sampler.count(), updates)
	}
}

func TestSubAgentExecuteStopsWhenResourceGateIsCanceled(t *testing.T) {
	const gib = uint64(1 << 30)
	sampler := &scriptedResourceSampler{hosts: []resourcepolicy.Host{{
		Total: 16 * gib, Available: 512 << 20, Pressure: resourcepolicy.PressureCritical, PressureKnown: true,
	}}}
	tool := NewSubAgentTool(SubAgentSpec{
		Name:         "blocked-child",
		ResourceGate: &resourcepolicy.Gate{Sampler: sampler, MaxWait: time.Second},
		NewRunConfig: func() RunConfig { return RunConfig{} },
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := tool.Execute(ctx, "call", json.RawMessage(`{"prompt":"do work"}`), nil)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "blocked-child") {
		t.Fatalf("err=%v", err)
	}
}
