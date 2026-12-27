package agenttool

import (
	"errors"
	"testing"

	"github.com/getan/golder/internal/resourceguard"
)

func TestResourceOutcomeIsExplicitAndNonRetryable(t *testing.T) {
	if err, _ := resourceExceeded(nil); err != nil {
		t.Fatal("absent resource evidence became a resource failure")
	}
	out := &resourceguard.Outcome{Event: resourceguard.Event{Cause: resourceguard.CauseJobMemory, Bytes: 21, Limit: 20, Estimated: true}, EffectUnknown: true}
	err, details := resourceExceeded(out)
	if err == nil || !errors.Is(err, resourceguard.ErrExceeded) || isRetryableToolError(err) || details["cleanup_known"] != false || details["effect_unknown"] != true {
		t.Fatalf("error=%v details=%+v", err, details)
	}
}

func TestUnknownCleanupIsNotReportedAsSuccess(t *testing.T) {
	message, details := resourceCleanupIncomplete(&resourceguard.Outcome{Cleanup: resourceguard.CleanupResult{Unknown: true}, EffectUnknown: true})
	if message == "" || details["code"] != "cleanup_incomplete" || details["effect_unknown"] != true {
		t.Fatalf("message=%q details=%+v", message, details)
	}
	message, _ = resourceCleanupIncomplete(&resourceguard.Outcome{Cleanup: resourceguard.CleanupResult{KnownGone: true}})
	if message != "" {
		t.Fatalf("confirmed cleanup reported an error: %q", message)
	}
}
