//go:build !windows

package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/resourceguard"
)

type testLiveSampler struct{ resourceguard.Sampler }

func (testLiveSampler) Host(context.Context) (resourceguard.Host, error) {
	return resourceguard.Host{Total: 100, Available: 80, Pressure: resourceguard.PressureNormal, PressureKnown: true}, nil
}

func (testLiveSampler) Resident(context.Context, resourceguard.Identity) (uint64, error) {
	return 1, nil
}

type rejectSignal struct{}

func (rejectSignal) Signal(context.Context, resourceguard.Identity, bool) error {
	return errors.New("unexpected signal")
}

type uncertainLaunchGuard struct{ admissionGuard }

func (*uncertainLaunchGuard) Release(_ context.Context, start func() error) error {
	if err := start(); err != nil {
		return err
	}
	return errors.New("guardian response lost")
}

func TestResourceReservationTransfersToBackgroundSession(t *testing.T) {
	guard := &admissionGuard{}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	tool := &BashTool{Dir: t.TempDir(), Sessions: sessions}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) { return guard, nil })
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 1","yield_time_ms":250}`)}, nil)
	if result.IsError || guard.attached.Load() != 1 || guard.stopped.Load() != 0 || guard.completed.Load() != 0 {
		t.Fatalf("background result=%+v attach=%d stop=%d complete=%d", result, guard.attached.Load(), guard.stopped.Load(), guard.completed.Load())
	}
	list := sessions.List()
	if len(list) != 1 {
		t.Fatalf("sessions=%+v", list)
	}
	session, ok := sessions.Get(list[0].ID)
	if !ok || !session.Wait(t.Context(), 3*time.Second, execsess.WaitExit) {
		t.Fatal("background session did not finish")
	}
	if guard.stopped.Load() != 0 || guard.completed.Load() != 1 {
		t.Fatalf("guard released before completion: stop=%d complete=%d", guard.stopped.Load(), guard.completed.Load())
	}
}

func TestGuardedSandboxDenialDoesNotReplayWithoutReservation(t *testing.T) {
	guard := &admissionGuard{}
	runner := &countedRunner{}
	asked := 0
	tool := &BashTool{Dir: t.TempDir(), Sandbox: runner, ForceSandbox: true, Permissions: permissions.New(permissions.Auto),
		OnSandboxDenied: func(context.Context, string, string) SandboxDenialAnswer {
			asked++
			return SandboxDenialReAdmitted
		}}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) { return guard, nil })
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"command":"go build -o /Volumes/External/build/out ."}`)}, nil)
	if !result.IsError || runner.runs != 1 || asked != 0 || guard.attached.Load() != 1 {
		t.Fatalf("result=%+v runs=%d asked=%d attaches=%d", result, runner.runs, asked, guard.attached.Load())
	}
}

func TestGuardedPartialLaunchReportsUnknownAndStopsWorker(t *testing.T) {
	guard := &uncertainLaunchGuard{}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	cfg := newExecCfg(t, &BashTool{Dir: t.TempDir(), Sessions: sessions})
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) { return guard, nil })
	latch := &ResourceStopLatch{}
	ctx := WithResourceStopLatch(t.Context(), latch)
	result, _ := executeToolCall(ctx, cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"command":"true"}`)}, nil)
	if !result.IsError || latch.Code() != "cleanup_incomplete" || !strings.Contains(agentcore.ContentToText(result.Content), "state is unknown") {
		t.Fatalf("partial launch result=%+v latch=%q", result, latch.Code())
	}
}

func TestLocalAdmissionRunsARegisteredCommand(t *testing.T) {
	sampler := testLiveSampler{Sampler: resourceguard.NewSystemSampler()}
	owner, exists, err := sampler.Lookup(t.Context(), os.Getpid())
	if err != nil || !exists {
		t.Fatalf("owner lookup: %+v, %t, %v", owner, exists, err)
	}
	limits := resourceguard.Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := resourceguard.NewSupervisor(limits, sampler, rejectSignal{}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	tool := &BashTool{Dir: t.TempDir(), Sessions: sessions}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = LocalResourceAdmission{Supervisor: supervisor, Owner: owner.Identity}
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"command":"printf guarded"}`)}, nil)
	if result.IsError || textOf(result) != "guarded" {
		t.Fatalf("guarded result=%+v", result)
	}
}
