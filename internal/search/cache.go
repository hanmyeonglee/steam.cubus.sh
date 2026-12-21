package search

import (
	"container/list"
	"context"
	"errors"
	"sync"
)

const defaultVectorCacheCapacity = 4096

var errSingleflightPanicked = errors.New("vector cache compute panicked")

type vectorCacheKey struct {
	channel string
	modelID string
	query   string
}

type vectorCacheEntry struct {
	key vectorCacheKey
	val string
}

type inflightEmbed struct {
	done         chan struct{}
	val          string
	err          error
	leaderCtxErr error
}

// vectorCache is a concurrency-safe bounded LRU cache with singleflight deduplication
// for formatted pgvector halfvec query literals.
type vectorCache struct {
	mu       sync.Mutex
	capacity int
	items    map[vectorCacheKey]*list.Element
	order    *list.List // front = MRU, back = LRU
	inflight map[vectorCacheKey]*inflightEmbed
}

func newVectorCache(capacity int) *vectorCache {
	if capacity <= 0 {
		capacity = defaultVectorCacheCapacity
	}
	return &vectorCache{
		capacity: capacity,
		items:    make(map[vectorCacheKey]*list.Element, min(capacity, 256)),
		order:    list.New(),
		inflight: make(map[vectorCacheKey]*inflightEmbed),
	}
}

func (c *vectorCache) get(key vectorCacheKey) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*vectorCacheEntry).val, true
	}
	return "", false
}

func (c *vectorCache) putLocked(key vectorCacheKey, val string) {
	if val == "" {
		return
	}
	if elem, ok := c.items[key]; ok {
		elem.Value.(*vectorCacheEntry).val = val
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&vectorCacheEntry{key: key, val: val})
	c.items[key] = elem
	for len(c.items) > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*vectorCacheEntry).key)
	}
}

func (c *vectorCache) put(key vectorCacheKey, val string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(key, val)
}

// getOrCompute returns a cached halfvec literal or deduplicates concurrent callers for the same key.
func (c *vectorCache) getOrCompute(ctx context.Context, key vectorCacheKey, compute func(context.Context) (string, error)) (string, error) {
	for {
		c.mu.Lock()
		if elem, ok := c.items[key]; ok {
			c.order.MoveToFront(elem)
			val := elem.Value.(*vectorCacheEntry).val
			c.mu.Unlock()
			return val, nil
		}
		if call, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			select {
			case <-call.done:
				// If the leader failed due to its own context cancellation/deadline, retry cleanly.
				if call.err != nil && call.leaderCtxErr != nil && ctx.Err() == nil {
					continue
				}
				return call.val, call.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		call := &inflightEmbed{done: make(chan struct{})}
		c.inflight[key] = call
		c.mu.Unlock()

		var (
			val          string
			err          error
			leaderCtxErr error
			completed    bool
		)
		func() {
			defer func() {
				c.mu.Lock()
				if completed {
					if err == nil && val != "" {
						c.putLocked(key, val)
					}
					call.val = val
					call.err = err
					call.leaderCtxErr = leaderCtxErr
				} else {
					call.err = errSingleflightPanicked
				}
				delete(c.inflight, key)
				close(call.done)
				c.mu.Unlock()
			}()
			val, err = compute(ctx)
			leaderCtxErr = ctx.Err()
			completed = true
		}()

		return val, err
	}
}
