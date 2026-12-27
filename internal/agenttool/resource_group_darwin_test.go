//go:build darwin

package agenttool

import (
	"context"
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/resourceguard"
)

type thresholdSampler struct {
	testLiveSampler
	over atomic.Bool
}

func (s *thresholdSampler) Resident(context.Context, resourceguard.Identity) (uint64, error) {
	if s.over.Load() {
		return 21, nil
	}
	return 1, nil
}

func TestDarwinGroupAdmissionRunsRegisteredCommand(t *testing.T) {
	if os.Getenv("GOLDER_TEST_OWNED_SIGNALS") != "1" {
		t.Skip("explicit owned-group signal probe not requested")
	}
	sampler := testLiveSampler{Sampler: resourceguard.NewSystemSampler()}
	owner, exists, err := sampler.Lookup(t.Context(), os.Getpid())
	if err != nil || !exists {
		t.Fatalf("owner lookup: %+v, %t, %v", owner, exists, err)
	}
	limits := resourceguard.Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := resourceguard.NewGroupSupervisor(limits, sampler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	cfg := newExecCfg(t, &BashTool{Dir: t.TempDir(), Sessions: sessions})
	cfg.ResourceAdmission = LocalResourceAdmission{Supervisor: supervisor, Owner: owner.Identity}
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"command":"printf guarded"}`)}, nil)
	if result.IsError || textOf(result) != "guarded" {
		t.Fatalf("guarded result=%+v", result)
	}
}

func TestDarwinGroupAdmissionStopsOverBudgetCommand(t *testing.T) {
	if os.Getenv("GOLDER_TEST_OWNED_SIGNALS") != "1" {
		t.Skip("explicit owned-group signal probe not requested")
	}
	sampler := &thresholdSampler{testLiveSampler: testLiveSampler{Sampler: resourceguard.NewSystemSampler()}}
	owner, exists, err := sampler.Lookup(t.Context(), os.Getpid())
	if err != nil || !exists {
		t.Fatalf("owner lookup: %+v, %t, %v", owner, exists, err)
	}
	limits := resourceguard.Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := resourceguard.NewGroupSupervisor(limits, sampler, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = supervisor.Run(ctx, 10*time.Millisecond, nil) }()
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	cfg := newExecCfg(t, &BashTool{Dir: t.TempDir(), Sessions: sessions})
	cfg.ResourceAdmission = LocalResourceAdmission{Supervisor: supervisor, Owner: owner.Identity}
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 2","yield_time_ms":250}`)}, nil)
	if result.IsError {
		t.Fatalf("background start: %+v", result)
	}
	list := sessions.List()
	if len(list) != 1 {
		t.Fatalf("sessions=%+v", list)
	}
	session, ok := sessions.Get(list[0].ID)
	if !ok {
		t.Fatal("session disappeared")
	}
	triggered := time.Now()
	sampler.over.Store(true)
	if !session.Wait(t.Context(), 3*time.Second, execsess.WaitExit) {
		t.Fatal("over-budget session did not stop")
	}
	if elapsed := time.Since(triggered); elapsed >= 1200*time.Millisecond {
		t.Fatalf("over-budget command was not stopped promptly: %s", elapsed)
	}
	snap := session.Snapshot()
	if snap.Resource == nil || snap.Resource.Event.Cause != resourceguard.CauseJobMemory || !snap.Resource.Cleanup.KnownGone || !snap.Resource.EffectUnknown {
		t.Fatalf("resource stop = %+v", snap.Resource)
	}
}
