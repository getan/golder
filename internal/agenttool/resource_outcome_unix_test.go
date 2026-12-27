//go:build !windows

package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/resourceguard"
)

type outcomeGuard struct{}

func (outcomeGuard) AttachPID(context.Context, int) error                { return nil }
func (outcomeGuard) Release(_ context.Context, start func() error) error { return start() }
func (outcomeGuard) Stop(context.Context, resourceguard.Event) resourceguard.Outcome {
	return resourceguard.Outcome{}
}
func (outcomeGuard) Complete(context.Context) resourceguard.Outcome {
	return resourceguard.Outcome{Event: resourceguard.Event{Cause: resourceguard.CauseJobMemory, Bytes: 21, Limit: 20, Estimated: true},
		Cleanup: resourceguard.CleanupResult{KnownGone: true}, EffectUnknown: true}
}

func TestBackgroundResourceStopDoesNotOfferSandboxRetry(t *testing.T) {
	m := execsess.NewManager()
	t.Cleanup(m.KillAll)
	s, err := m.Start(execsess.StartRequest{Argv: []string{"/bin/sh", "-c", `printf 'operation not permitted'; exit 1`},
		Guard: outcomeGuard{}, Context: t.Context(), Sandbox: execsess.SandboxInfo{Envelope: "sandbox"}})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Wait(t.Context(), time.Second, execsess.WaitExit) {
		t.Fatal("guarded session did not exit")
	}
	args, _ := json.Marshal(map[string]any{"bash_id": s.ID, "yield_time_ms": 1})
	result, err := (&WriteStdinTool{Sessions: m}).Execute(t.Context(), "call", args, nil)
	if err != nil {
		t.Fatal(err)
	}
	text := agentcore.ContentToText(result.Content)
	if !result.IsError || !strings.Contains(text, "resource_exceeded") || strings.Contains(text, sandboxEscalationHint) {
		t.Fatalf("resource result = %+v, text=%q", result, text)
	}
}
