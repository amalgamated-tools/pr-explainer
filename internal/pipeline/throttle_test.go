package pipeline

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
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

func TestThrottleConcurrent(t *testing.T) {
	var calls atomic.Int32
	f := throttle(time.Hour, func(context.Context) error {
		calls.Add(1)
		time.Sleep(10 * time.Millisecond)
		return nil
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { f(context.Background()) })
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("calls = %d, want 1", n)
	}
}
