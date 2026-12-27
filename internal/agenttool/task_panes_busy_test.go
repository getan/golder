package agenttool

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/browserctl"
)

func TestBrowserCloseStatusRejectsIncompleteState(t *testing.T) {
	for _, raw := range []string{`{}`, `{"busy":false}`, `{"paused":false}`, `null`, `not-json`} {
		t.Run(raw, func(t *testing.T) {
			fake := &fakeBrowser{replies: map[string]string{"interaction.status": raw}}
			_, err := browserCloseStatus(t.Context(), browserctl.NewWithTransport("stub", fake), "browser-1")
			if err == nil || !strings.Contains(err.Error(), "no close sent") {
				t.Fatalf("state %q: err=%v", raw, err)
			}
		})
	}
}

func TestWaitForBrowserIdle(t *testing.T) {
	t.Run("busy then idle", func(t *testing.T) {
		calls := 0
		err := waitForBrowserIdle(t.Context(), func(context.Context) (browserTakeoverStatusValue, error) {
			calls++
			return browserTakeoverStatusValue{Busy: calls == 1, Action: "navigate"}, nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("timeout reports action", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		err := waitForBrowserIdle(ctx, func(context.Context) (browserTakeoverStatusValue, error) {
			return browserTakeoverStatusValue{Busy: true, Action: "navigate"}, nil
		})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), `action "navigate"`) || !strings.Contains(err.Error(), "no close sent") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("pause while waiting", func(t *testing.T) {
		calls := 0
		err := waitForBrowserIdle(t.Context(), func(context.Context) (browserTakeoverStatusValue, error) {
			calls++
			return browserTakeoverStatusValue{Busy: calls == 1, Paused: calls == 2}, nil
		})
		if !errors.Is(err, ErrTaskBrowserPaused) || calls != 2 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("status error is not retried", func(t *testing.T) {
		want := errors.New("status unavailable")
		calls := 0
		err := waitForBrowserIdle(t.Context(), func(context.Context) (browserTakeoverStatusValue, error) {
			calls++
			return browserTakeoverStatusValue{}, want
		})
		if !errors.Is(err, want) || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("canceled before status", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		err := waitForBrowserIdle(ctx, func(context.Context) (browserTakeoverStatusValue, error) {
			calls++
			return browserTakeoverStatusValue{}, nil
		})
		if !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
}
