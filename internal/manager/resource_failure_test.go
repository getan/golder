package manager

import "testing"

func TestResourceFailureIsNeverAutomaticallyRetryable(t *testing.T) {
	for _, reason := range []string{
		"resource_exceeded: job memory limit",
		"resource_exceeded: timeout while stopping worker",
		"resource_exceeded: 429 in previous output",
	} {
		code, retryable := ClassifyFailure(reason)
		if code != FailureResourceLimit || retryable {
			t.Errorf("%q: got %q retryable=%t", reason, code, retryable)
		}
	}
}

func TestResourceUnavailableAndCleanupAreNotRetryable(t *testing.T) {
	for reason, want := range map[string]FailureCode{
		"resource_unavailable: timeout": FailureResourceUnavailable,
		"cleanup_incomplete: timeout":   FailureCleanup,
	} {
		code, retryable := ClassifyFailure(reason)
		if code != want || retryable {
			t.Errorf("%q: got %q retryable=%t", reason, code, retryable)
		}
	}
}
