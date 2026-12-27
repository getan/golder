//go:build darwin || linux

package resourceguard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This exercises real local IPC and reservations without launching a command
// or allocating a large workload. Host pressure is deliberately deterministic.
func TestGuardianReloadsPolicyAfterActiveReservationFinishes(t *testing.T) {
	root, err := os.MkdirTemp("", "golder-policy-")
	if err != nil {
		t.Fatal(err)
	}
	state, policy := filepath.Join(root, "state"), filepath.Join(root, "policy.toml")
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(guardianReadyWriter, 1)
	done := make(chan error, 1)
	go func() {
		done <- runGuardianHelperWithPolicy(ctx, state, ready, func(context.Context) error { return nil }, stableGuardianTestSampler{Sampler: NewSystemSampler()}, func(total uint64) (Limits, error) {
			return LoadLimitsFile(policy, total)
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("guardian test service did not stop")
		}
		_ = os.RemoveAll(root)
	})
	select {
	case data := <-ready:
		var status guardianReady
		if err := json.Unmarshal(data, &status); err != nil || !status.Ready {
			select {
			case err := <-done:
				done <- err
				if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) {
					t.Skipf("local guardian capability unavailable: %v", err)
				}
				t.Fatalf("guardian startup %s: %v", data, err)
			case <-time.After(time.Second):
				t.Fatalf("guardian readiness %s: %v", data, err)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("guardian did not report readiness")
	}
	client := &GuardianClient{root: state}
	operation, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	conn, token, err := client.Connect(operation)
	if err != nil {
		t.Fatal(err)
	}
	work, err := NewGuardianWorkForScope(operation, conn, token, Scope{ID: "config", Kind: ScopeMain})
	if err != nil {
		t.Fatal(err)
	}
	stopAttempted := false
	t.Cleanup(func() {
		if !stopAttempted {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			work.Stop(cleanup, Event{})
		}
	})
	if err := os.WriteFile(policy, []byte("job_hard_mib = 1024\ntotal_hard_mib = 3072\nmax_jobs = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForStatus := func(match func(Status) bool) Status {
		t.Helper()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			status, running, err := client.ProbeExisting(operation)
			if err != nil || !running {
				t.Fatalf("guardian probe: running=%t err=%v", running, err)
			}
			if match(status) {
				return status
			}
			select {
			case <-operation.Done():
				t.Fatalf("guardian status did not converge: %+v", status)
			case <-ticker.C:
			}
		}
	}
	old := waitForStatus(func(s Status) bool { return s.PolicyPending })
	if old.Active != 1 || old.Limits.MaxJobs != 2 || old.RequestedLimits == nil || old.RequestedLimits.MaxJobs != 1 {
		t.Fatalf("active policy transition = %+v", old)
	}
	stopAttempted = true
	if out := work.Stop(operation, Event{}); !out.Cleanup.KnownGone || out.Cleanup.Unknown {
		t.Fatalf("reservation cleanup=%+v", out)
	}
	current := waitForStatus(func(s Status) bool { return !s.PolicyPending && s.Ready && s.Limits.MaxJobs == 1 })
	if current.Limits.JobHard != 1<<30 || current.Limits.TotalHard != 3<<30 {
		t.Fatalf("new policy=%+v", current.Limits)
	}
	if err := os.WriteFile(policy, []byte("max_jobs = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := waitForStatus(func(s Status) bool { return s.PolicyError != "" })
	if invalid.Ready || invalid.Limits != current.Limits {
		t.Fatalf("invalid policy changed effective protection: %+v", invalid)
	}
	conn, token, err = client.Connect(operation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewGuardianWorkForScope(operation, conn, token, Scope{ID: "invalid-config", Kind: ScopeMain}); err == nil || !strings.Contains(err.Error(), "command not started") {
		t.Fatalf("invalid policy did not reject reservation before launch: %v", err)
	}
	if err := os.WriteFile(policy, []byte("max_jobs = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForStatus(func(s Status) bool { return s.PolicyError == "" && s.Ready })
}
