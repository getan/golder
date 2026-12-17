package provider

import (
	"context"
	"os"
	"time"
)

// Stream watchdog defaults.
//
// These windows measure stalls, not how long a model may think:
//   - Idle is wire silence: any bytes, including SSE keep-alives, reset it.
//   - FirstContent is the wait before the model produces real output; lifecycle
//     frames and keep-alives prove the connection is alive, not that the model
//     is making progress, so they never extend this window.
//   - ContentStall is the gap after real output has started; text, thinking and
//     tool-call deltas reset it, while keep-alives and lifecycle frames do not.
//
// There is deliberately no cap on total reasoning time. A reasoning model may
// stream thinking for minutes without text or a tool call; that is progress,
// and the provider's own output limit or the user's interrupt is the right
// bound.
const (
	defaultIdleTimeout         = 90 * time.Second
	defaultFirstContentTimeout = 2 * time.Minute
	// stallFactor derives the default content-stall window from the effective
	// idle window when no explicit ContentStall override is configured: 20%
	// slack lets a slow-but-progressing stream survive gaps that are not yet
	// wire-level silence.
	stallFactor = 1.2
)

// Environment overrides for the process-wide defaults. Request-scoped
// StreamTimeouts (see withStreamTimeouts) take precedence over them.
const (
	envStreamIdleTimeout         = "GOLDER_STREAM_IDLE_TIMEOUT"
	envStreamFirstContentTimeout = "GOLDER_STREAM_FIRST_CONTENT_TIMEOUT"
	envStreamContentStallTimeout = "GOLDER_STREAM_CONTENT_STALL_TIMEOUT"
)

// streamTimeoutsKey carries a request's explicit watchdog budget through the
// driver and HTTP/SDK layers. Ordinary turns leave it unset and keep the
// environment/default windows; a long-running compaction summary can give an
// unusually large request the time a cold prefill legitimately needs without
// changing every other stream in the process.
type streamTimeoutsKey struct{}

func withStreamTimeouts(ctx context.Context, t StreamTimeouts) context.Context {
	if t.Idle <= 0 && t.FirstContent <= 0 && t.ContentStall <= 0 {
		return ctx
	}
	return context.WithValue(ctx, streamTimeoutsKey{}, t)
}

func streamTimeoutsFromContext(ctx context.Context) (StreamTimeouts, bool) {
	if ctx == nil {
		return StreamTimeouts{}, false
	}
	t, ok := ctx.Value(streamTimeoutsKey{}).(StreamTimeouts)
	return t, ok
}

// streamTimeoutEnv reads one positive Go duration from the environment. An
// absent, malformed or non-positive value is ignored so a typo falls back to
// the safe default rather than disabling a watchdog.
func streamTimeoutEnv(name string) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// resolveStreamTimeouts applies one precedence rule everywhere:
// request override > environment > built-in default.
//
// If a request overrides Idle without setting ContentStall, the derived stall
// window follows that request's idle window; an explicit ContentStall (request
// or environment) is never overwritten by the derivation.
func resolveStreamTimeouts(ctx context.Context) StreamTimeouts {
	req, _ := streamTimeoutsFromContext(ctx)

	idle := defaultIdleTimeout
	if d := streamTimeoutEnv(envStreamIdleTimeout); d > 0 {
		idle = d
	}
	first := defaultFirstContentTimeout
	if d := streamTimeoutEnv(envStreamFirstContentTimeout); d > 0 {
		first = d
	}
	envStall := streamTimeoutEnv(envStreamContentStallTimeout)
	stall := envStall
	if stall <= 0 {
		stall = time.Duration(float64(idle) * stallFactor)
	}

	if req.Idle > 0 {
		idle = req.Idle
		if envStall <= 0 && req.ContentStall <= 0 {
			stall = time.Duration(float64(idle) * stallFactor)
		}
	}
	if req.FirstContent > 0 {
		first = req.FirstContent
	}
	if req.ContentStall > 0 {
		stall = req.ContentStall
	}
	return StreamTimeouts{
		Idle:         idle,
		FirstContent: first,
		ContentStall: stall,
	}
}

// idleTimeoutFor resolves the request's idle window. Keep-alives count as
// bytes, so this is the silence-on-the-socket bound, not the output bound.
func idleTimeoutFor(ctx context.Context) time.Duration {
	return resolveStreamTimeouts(ctx).Idle
}

// stallTimeoutFor resolves the content-stall window: the gap after real model
// output has started that may pass without another text/thinking/tool delta.
func stallTimeoutFor(ctx context.Context) time.Duration {
	return resolveStreamTimeouts(ctx).ContentStall
}

// firstContentTimeout resolves the wait before the model produces its first
// real output (text, thinking or a tool call). Lifecycle frames and keep-alives
// do not satisfy this window.
func firstContentTimeout(ctx context.Context) time.Duration {
	return resolveStreamTimeouts(ctx).FirstContent
}

// idleTimeout and stallTimeout are the context-free defaults used by message
// formatting and transports whose request context is not available. Watchdog
// failures carry their own resolved window in StreamWatchdogError.
func idleTimeout() time.Duration {
	return idleTimeoutFor(context.Background())
}

func stallTimeout() time.Duration {
	return stallTimeoutFor(context.Background())
}
