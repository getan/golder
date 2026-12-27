package agenttool

import (
	"context"
	"errors"
	"testing"
)

func TestWaitForSharedPaneStopRetriesOnlyKnownBusy(t *testing.T) {
	calls := 0
	state, err := waitForSharedPaneStop(t.Context(), func(context.Context) (string, error) {
		calls++
		if calls == 1 {
			return "busy", nil
		}
		return "requested", nil
	})
	if err != nil || state != "requested" || calls != 2 {
		t.Fatalf("state=%q err=%v calls=%d", state, err, calls)
	}
}

func TestWaitForSharedPaneStopNeverRetriesUnknownOrProtected(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		err         error
	}{
		{"protected", "protected", nil},
		{"unknown", "unknown", nil},
		{"transport error", "", errors.New("unknown outcome")},
		{"busy with error", "busy", errors.New("unknown outcome")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			state, err := waitForSharedPaneStop(t.Context(), func(context.Context) (string, error) {
				calls++
				return tc.state, tc.err
			})
			if state != tc.state || !errors.Is(err, tc.err) || calls != 1 {
				t.Fatalf("state=%q err=%v calls=%d", state, err, calls)
			}
		})
	}
}

func TestWaitForSharedPaneStopDoesNotReplayAfterAmbiguousError(t *testing.T) {
	calls := 0
	transportErr := errors.New("connection lost")
	state, err := waitForSharedPaneStop(t.Context(), func(context.Context) (string, error) {
		calls++
		if calls == 1 {
			return "busy", nil
		}
		return "", transportErr
	})
	if state != "" || !errors.Is(err, transportErr) || calls != 2 {
		t.Fatalf("state=%q err=%v calls=%d", state, err, calls)
	}
}

func TestWaitForSharedPaneStopHonorsCancellationWhileBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	state, err := waitForSharedPaneStop(ctx, func(context.Context) (string, error) {
		calls++
		cancel()
		return "busy", nil
	})
	if err != nil || state != "busy" || calls != 1 {
		t.Fatalf("state=%q err=%v calls=%d", state, err, calls)
	}
}
