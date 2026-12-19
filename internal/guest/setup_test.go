package guest

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestHelperRetriesAfterFailureAndSharesSuccess(t *testing.T) {
	var calls atomic.Int32
	failed := errors.New("compiler failed")
	get := cachedHelper(func(context.Context) ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, failed
		}
		return []byte("helper"), nil
	})
	if _, err := get(t.Context()); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	for range 8 {
		t.Run("caller", func(t *testing.T) {
			t.Parallel()
			data, err := get(t.Context())
			if err != nil || string(data) != "helper" {
				t.Fatalf("got %q: %v", data, err)
			}
		})
	}
	t.Cleanup(func() {
		if n := calls.Load(); n != 2 {
			t.Errorf("compiled %d times, want 2", n)
		}
	})
}

func TestHelperCancellationIsLocalToCaller(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	get := cachedHelper(func(ctx context.Context) ([]byte, error) {
		select {
		case <-started:
			return []byte("retry"), nil
		default:
			close(started)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	owner, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := get(owner); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waiting, leave := context.WithCancel(ctx)
	leave()
	if _, err := get(waiting); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter: %v", err)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("owner: %v", err)
	}
	data, err := get(ctx)
	if err != nil || string(data) != "retry" {
		t.Fatalf("retry got %q: %v", data, err)
	}
}
