package lock

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAcquireExcludesAndReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "test.lock")
	release, err := Acquire(context.Background(), path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(context.Background(), path, 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Acquire with no wait: %v, want ErrBusy", err)
	}
	if _, err := Acquire(context.Background(), path, 60*time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Acquire with a short wait: %v, want ErrBusy", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Acquire(ctx, path, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with a cancelled context: %v", err)
	}

	// A waiter gets the lock as soon as it is released.
	got := make(chan error, 1)
	go func() {
		again, err := Acquire(context.Background(), path, 5*time.Second)
		if err == nil {
			again()
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	release()
	if err := <-got; err != nil {
		t.Fatalf("waiter: %v", err)
	}
}

func TestAcquireIsMutuallyExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	var inside, overlaps atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				release, err := Acquire(context.Background(), path, 10*time.Second)
				if err != nil {
					t.Error(err)
					return
				}
				if inside.Add(1) != 1 {
					overlaps.Add(1)
				}
				// Stay inside long enough for a second holder to show up.
				time.Sleep(time.Millisecond)
				inside.Add(-1)
				release()
			}
		}()
	}
	wg.Wait()
	if n := overlaps.Load(); n != 0 {
		t.Fatalf("%d overlapping holders", n)
	}
}
