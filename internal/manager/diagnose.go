package manager

import "strings"

// workerReasonOrNone keeps an error message readable when a worker carries no
// reason at all.
func workerReasonOrNone(worker Worker) string {
	if worker.Reason != "" {
		return worker.Reason
	}
	return "no reason recorded"
}

// ClassifyFailure maps a bounded worker-reported reason onto a code a caller can
// act on. It is deliberately heuristic: an unrecognised reason stays
// task_runtime_failed and non-retryable, so nothing is retried on a guess.
func ClassifyFailure(reason string) (FailureCode, bool) {
	r := strings.ToLower(reason)
	switch {
	case strings.Contains(r, "resource_exceeded"):
		return FailureResourceLimit, false
	case strings.Contains(r, "resource_unavailable"):
		return FailureResourceUnavailable, false
	case strings.Contains(r, "cleanup_incomplete"):
		return FailureCleanup, false
	case strings.Contains(r, "authentication"), strings.Contains(r, "401"), strings.Contains(r, "invalid api key"):
		return FailureAuthentication, false
	case strings.Contains(r, "429"), strings.Contains(r, "rate limit"):
		return FailureRateLimited, true
	case strings.Contains(r, "could not reach a response"), strings.Contains(r, "connection refused"),
		strings.Contains(r, "no such host"), strings.Contains(r, "timeout"), strings.Contains(r, "connection reset"):
		return FailureProviderUnreachable, true
	case strings.Contains(r, "model not found"), strings.Contains(r, "unknown model"):
		return FailureModelNotFound, false
	case strings.Contains(r, "invalid_request"), strings.Contains(r, "400"):
		return FailureInvalidRequest, false
	case strings.Contains(r, "operator_required"):
		return FailureOperatorRequired, false
	case strings.Contains(r, "pane cleanup"):
		return FailureCleanup, false
	default:
		return FailureTaskRuntime, false
	}
}
