package identitycache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testOptions() Options {
	return Options{
		Capacity: 3, MaxConcurrent: 2, Timeout: time.Second,
		StaleTTL: time.Second, RateBackoff: 30 * time.Millisecond,
	}
}

func success(key string, ttl time.Duration) Result {
	now := time.Now()
	return Result{
		Identity:  Identity{Username: key, AvatarURL: "avatar", FetchedAt: now},
		ExpiresAt: now.Add(ttl),
	}
}

func TestCoalescesConcurrentLookupsAndCachesIdentity(t *testing.T) {
	var calls atomic.Int32
	block := make(chan struct{})
	cache := New(func(ctx context.Context, key string) Result {
		calls.Add(1)
		<-block
		return success(key, time.Second)
	}, testOptions())

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := cache.Get(context.Background(), "1")
			if err != nil || got.Username != "1" {
				t.Errorf("unexpected result: %+v %v", got, err)
			}
		}()
	}
	close(block)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream called %d times, want 1", got)
	}
	if _, err := cache.Get(context.Background(), "1"); err != nil || calls.Load() != 1 {
		t.Fatalf("cache hit made upstream request: %v (%d)", err, calls.Load())
	}
}

func TestLRUAndExpiration(t *testing.T) {
	options := testOptions()
	options.Capacity = 2
	var calls atomic.Int32
	cache := New(func(ctx context.Context, key string) Result {
		calls.Add(1)
		ttl := time.Second
		if key == "expired" {
			ttl = 2 * time.Millisecond
		}
		return success(key, ttl)
	}, options)

	for _, key := range []string{"a", "b", "a", "c", "a"} {
		if _, err := cache.Get(context.Background(), key); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("LRU did not keep recently accessed entries: %d", calls.Load())
	}
	_, _ = cache.Get(context.Background(), "b")
	if calls.Load() != 4 {
		t.Fatal("least recently used entry was not evicted")
	}
	_, _ = cache.Get(context.Background(), "expired")
	time.Sleep(5 * time.Millisecond)
	_, _ = cache.Get(context.Background(), "expired")
	if calls.Load() != 6 {
		t.Fatal("expired entry was not refreshed")
	}
}

func TestNegativeRetryAndStaleFallback(t *testing.T) {
	var calls atomic.Int32
	cache := New(func(ctx context.Context, key string) Result {
		switch calls.Add(1) {
		case 1:
			return success("original", 2*time.Millisecond)
		case 2:
			return Result{Err: ErrBusy, ExpiresAt: time.Now().Add(2 * time.Millisecond)}
		default:
			return Result{Err: ErrNotFound, ExpiresAt: time.Now().Add(time.Second)}
		}
	}, testOptions())
	got, err := cache.Get(context.Background(), "1")
	if err != nil || got.Username != "original" {
		t.Fatalf("initial lookup: %+v %v", got, err)
	}
	time.Sleep(5 * time.Millisecond)
	got, err = cache.Get(context.Background(), "1")
	if err != nil || got.Username != "original" {
		t.Fatalf("transient errors should preserve stale identity: %+v %v", got, err)
	}
	time.Sleep(5 * time.Millisecond)
	for range 2 {
		got, err = cache.Get(context.Background(), "1")
		if !errors.Is(err, ErrNotFound) || got.Username != "" {
			t.Fatalf("definite deletion must not return stale data: %+v %v", got, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatal("negative lookup was not cached")
	}
}

func TestConcurrentCapacityAndRateBackoff(t *testing.T) {
	options := testOptions()
	options.MaxConcurrent = 1
	started := make(chan struct{})
	release := make(chan struct{})
	cache := New(func(ctx context.Context, key string) Result {
		close(started)
		<-release
		return Result{Err: ErrRateLimited, ExpiresAt: time.Now().Add(time.Second)}
	}, options)
	done := make(chan error, 1)
	go func() {
		_, err := cache.Get(context.Background(), "1")
		done <- err
	}()
	<-started
	if _, err := cache.Get(context.Background(), "2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("cold lookup exceeded concurrency limit: %v", err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected rate limit: %v", err)
	}
	if _, err := cache.Get(context.Background(), "2"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("new ID bypassed shared rate-limit backoff: %v", err)
	}
}

func TestCancelledCallerDoesNotCancelSharedRequest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	cache := New(func(ctx context.Context, key string) Result {
		close(started)
		<-release
		if ctx.Err() != nil {
			return Result{Err: ctx.Err()}
		}
		return success(key, time.Second)
	}, testOptions())
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := cache.Get(ctx, "1")
		first <- err
	}()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller did not cancel promptly: %v", err)
	}
	close(release)
	got, err := cache.Get(context.Background(), "1")
	if err != nil || got.Username != "1" {
		t.Fatalf("shared request cancelled with caller: %+v %v", got, err)
	}
}
