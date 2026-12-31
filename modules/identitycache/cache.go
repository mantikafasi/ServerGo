// Package identitycache caches only public Discord identity data.
package identitycache

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

var (
	ErrNotFound    = errors.New("Discord user not found")
	ErrBusy        = errors.New("Discord identity lookup busy")
	ErrRateLimited = errors.New("Discord identity lookup rate limited")
)

type Identity struct {
	Username  string
	AvatarURL string
	FetchedAt time.Time
}

// Result can return either an identity or an error until ExpiresAt.
// A transient error or 404 is cached only until its short retry deadline.
type Result struct {
	Identity  Identity
	Err       error
	ExpiresAt time.Time
}

type Loader func(context.Context, string) Result

type Options struct {
	Capacity      int
	MaxConcurrent int
	MinInterval   time.Duration
	Timeout       time.Duration
	StaleTTL      time.Duration
	RateBackoff   time.Duration
}

type entry struct {
	key    string
	result Result
}

type flight struct {
	done   chan struct{}
	result Result
}

// Cache is a bounded LRU with per-key request coalescing and paced,
// concurrency-limited upstream lookups. It keeps only plain identity data.
type Cache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List
	flights map[string]*flight

	load       Loader
	options    Options
	nextStart  time.Time
	pauseUntil time.Time
}

func New(load Loader, options Options) *Cache {
	return &Cache{
		entries: make(map[string]*list.Element),
		lru:     list.New(),
		flights: make(map[string]*flight),
		load:    load,
		options: options,
	}
}

func (c *Cache) stale(result Result, now time.Time) bool {
	return result.Err == nil && result.Identity.Username != "" &&
		now.Before(result.Identity.FetchedAt.Add(c.options.StaleTTL))
}

func (c *Cache) Get(ctx context.Context, key string) (Identity, error) {
	now := time.Now()
	c.mu.Lock()
	var previous Result
	if elem := c.entries[key]; elem != nil {
		c.lru.MoveToFront(elem)
		previous = elem.Value.(*entry).result
		if now.Before(previous.ExpiresAt) {
			c.mu.Unlock()
			return previous.Identity, previous.Err
		}
	}
	// Always join an already running lookup before checking global capacity.
	f := c.flights[key]
	if f == nil {
		var busy error
		if now.Before(c.pauseUntil) {
			busy = ErrRateLimited
		} else if len(c.flights) >= c.options.MaxConcurrent {
			busy = ErrBusy
		}
		if busy != nil {
			c.mu.Unlock()
			if c.stale(previous, now) {
				return previous.Identity, nil
			}
			return Identity{}, busy
		}

		start := now
		if c.nextStart.After(start) {
			start = c.nextStart
		}
		c.nextStart = start.Add(c.options.MinInterval)
		f = &flight{done: make(chan struct{})}
		c.flights[key] = f
		go c.resolve(key, f, previous, start)
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.result.Identity, f.result.Err
	case <-ctx.Done():
		return Identity{}, ctx.Err()
	}
}

func (c *Cache) resolve(key string, f *flight, previous Result, start time.Time) {
	// A caller cancelling its HTTP request must not cancel lookup work
	// already shared by other callers.
	ctx, cancel := context.WithTimeout(context.Background(), c.options.Timeout)
	defer cancel()

	var result Result
	select {
	case <-time.After(time.Until(start)):
		c.mu.Lock()
		paused := time.Now().Before(c.pauseUntil)
		c.mu.Unlock()
		if paused {
			result = Result{Err: ErrRateLimited, ExpiresAt: time.Now().Add(c.options.RateBackoff)}
		} else {
			result = c.load(ctx, key)
		}
	case <-ctx.Done():
		result = Result{Err: ctx.Err()}
	}

	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if errors.Is(result.Err, ErrRateLimited) {
		// Existing Discord client also observes Discord's rate-limit buckets.
		c.pauseUntil = now.Add(c.options.RateBackoff)
	}
	if result.Err != nil && !errors.Is(result.Err, ErrNotFound) && c.stale(previous, now) {
		// Don't erase a usable identity on errors; retry when the temporary
		// deadline expires, but never serve stale data indefinitely.
		result.Identity = previous.Identity
		result.Err = nil
		if staleEnd := previous.Identity.FetchedAt.Add(c.options.StaleTTL); staleEnd.Before(result.ExpiresAt) {
			result.ExpiresAt = staleEnd
		}
	}

	if result.ExpiresAt.After(now) {
		if elem := c.entries[key]; elem != nil {
			elem.Value.(*entry).result = result
			c.lru.MoveToFront(elem)
		} else {
			c.entries[key] = c.lru.PushFront(&entry{key: key, result: result})
		}
		for c.lru.Len() > c.options.Capacity {
			last := c.lru.Back()
			delete(c.entries, last.Value.(*entry).key)
			c.lru.Remove(last)
		}
	} else if elem := c.entries[key]; elem != nil {
		delete(c.entries, key)
		c.lru.Remove(elem)
	}

	f.result = result
	delete(c.flights, key)
	close(f.done)
}
