package agenttool

import "github.com/getan/golder/internal/resourceguard"

func resourceExceeded(outcome *resourceguard.Outcome) (*resourceguard.ExceededError, map[string]any) {
	if outcome == nil || outcome.Event.Cause == "" {
		return nil, nil
	}
	known := outcome.Cleanup.KnownGone && !outcome.Cleanup.Unknown
	err := &resourceguard.ExceededError{Event: outcome.Event, CleanupKnown: known, EffectUnknown: outcome.EffectUnknown,
		SignalsAttempted: outcome.Cleanup.SignalsAttempted, SignalsDelivered: outcome.Cleanup.SignalsDelivered}
	return err, map[string]any{
		"code": "resource_exceeded", "cause": string(outcome.Event.Cause),
		"observed_bytes": outcome.Event.Bytes, "limit_bytes": outcome.Event.Limit,
		"total_bytes": outcome.Event.Total, "estimated": outcome.Event.Estimated,
		"cleanup_known": known, "effect_unknown": outcome.EffectUnknown,
		"signals_attempted": outcome.Cleanup.SignalsAttempted, "signals_delivered": outcome.Cleanup.SignalsDelivered,
	}
}

func resourceCleanupIncomplete(outcome *resourceguard.Outcome) (string, map[string]any) {
	if outcome == nil || outcome.Event.Cause != "" || outcome.Cleanup.KnownGone && !outcome.Cleanup.Unknown {
		return "", nil
	}
	return "cleanup_incomplete: managed process cleanup is unconfirmed; effect_unknown=true; do not automatically retry",
		map[string]any{"code": "cleanup_incomplete", "cleanup_known": false, "effect_unknown": true, "estimated": outcome.Cleanup.Estimated}
}
