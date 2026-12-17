package provider

import (
	"context"
	"time"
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

// idleTimeoutFor resolves the request's idle window. Keep-alives count as
// bytes, so this is the silence-on-the-socket bound, not the output bound.
func idleTimeoutFor(ctx context.Context) time.Duration {
	if t, ok := streamTimeoutsFromContext(ctx); ok && t.Idle > 0 {
		return t.Idle
	}
	return idleTimeout()
}

// stallTimeoutFor resolves the content-stall window. An explicit request budget
// wins; otherwise the normal relationship (the request's idle window times
// stallFactor) applies.
func stallTimeoutFor(ctx context.Context) time.Duration {
	if t, ok := streamTimeoutsFromContext(ctx); ok && t.ContentStall > 0 {
		return t.ContentStall
	}
	return time.Duration(float64(idleTimeoutFor(ctx)) * stallFactor)
}
