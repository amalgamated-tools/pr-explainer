package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestThrottle(t *testing.T) {
	calls := 0
	var result error
	f := throttle(time.Hour, func(context.Context) error { calls++; return result })
	ctx := context.Background()
	f(ctx)
	f(ctx)
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 within the interval", calls)
	}
	// Once the check fails, every call re-checks and keeps failing.
	g := throttle(0, func(context.Context) error { calls++; return result })
	result = &stop{"superseded", "x"}
	if err := g(ctx); !errors.As(err, new(*stop)) {
		t.Fatalf("want *stop, got %v", err)
	}
}
