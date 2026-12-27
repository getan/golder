package agenttool

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/getan/golder/internal/resourceguard"
)

func TestResourceExceededNeverAutomaticallyRetries(t *testing.T) {
	err := fmt.Errorf("outer: %w", errors.Join(&resourceguard.ExceededError{EffectUnknown: true}, context.DeadlineExceeded))
	if isRetryableToolError(err) {
		t.Fatalf("resource stop with a deadline cause was marked retryable: %v", err)
	}
}
