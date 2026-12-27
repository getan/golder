package resourceguard

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestLegacyGuardianChecksConfiguredPolicyBeforeReservation(t *testing.T) {
	for _, match := range []bool{false, true} {
		name := "mismatch"
		if match {
			name = "match"
		}
		t.Run(name, func(t *testing.T) {
			supervisor, sampler, _, _, conn, done := newRemoteFixture(t)
			limits := supervisor.Status().Limits
			if !match {
				limits.MaxJobs++
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			work, err := newRemoteWorkUnverifiedWithCheck(ctx, conn, "test-token", Scope{}, func(status Status) error {
				return compatibleGuardianPolicy(ctx, status, sampler, func(uint64) (Limits, error) { return limits, nil })
			})
			if !match {
				if err == nil || !strings.Contains(err.Error(), "command not started") || work != nil {
					t.Fatalf("legacy mismatch work=%v err=%v", work, err)
				}
				if active, waiting := supervisor.monitor.admission.Counts(); active != 0 || waiting != 0 {
					t.Fatalf("incompatible guardian got reservation: %d/%d", active, waiting)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				out := work.Stop(ctx, Event{})
				if !out.Cleanup.KnownGone || out.Cleanup.Unknown {
					t.Fatalf("unused reservation cleanup=%+v", out)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("guardian connection did not close")
			}
		})
	}
}

func TestNewGuardianDoesNotReadLegacyPolicyOnEachCall(t *testing.T) {
	status := Status{ProtocolVersion: guardianProtocolVersion, PolicyReloadSupported: true}
	if err := compatibleGuardianPolicy(t.Context(), status, nil, func(uint64) (Limits, error) {
		t.Fatal("current guardian unexpectedly loaded a legacy policy")
		return Limits{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	status.PolicyError = "invalid budget"
	if err := compatibleGuardianPolicy(t.Context(), status, nil, nil); err == nil || !strings.Contains(err.Error(), "command not started") {
		t.Fatalf("invalid running policy did not refuse before reservation: %v", err)
	}
}
