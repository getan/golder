package resourceguard

import (
	"errors"
	"fmt"
)

// ErrExceeded marks an intentional resource stop. It is not a transient error:
// the interrupted work may already have produced filesystem or remote effects.
var ErrExceeded = errors.New("resource_exceeded")

// ExceededError carries the observation and cleanup status to the owner without
// classifying arbitrary signals or exit codes as OOM.
type ExceededError struct {
	Event            Event
	CleanupKnown     bool
	EffectUnknown    bool
	CleanupDetails   string
	SignalsAttempted int
	SignalsDelivered int
}

func (e *ExceededError) Error() string {
	return fmt.Sprintf("resource_exceeded: cause=%s observed=%d limit=%d signals_delivered=%d/%d cleanup_known=%t effect_unknown=%t; do not automatically retry", e.Event.Cause, e.Event.Bytes, e.Event.Limit, e.SignalsDelivered, e.SignalsAttempted, e.CleanupKnown, e.EffectUnknown)
}

func (e *ExceededError) Unwrap() error { return ErrExceeded }
