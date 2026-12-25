package search

import (
	"container/list"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/pgvector/pgvector-go"
	"golang.org/x/text/unicode/norm"
)

const (
	defaultVectorCacheCapacity  = 4096
	defaultVectorCacheTTL       = 2 * time.Hour
	defaultVectorComputeTimeout = 10 * time.Second
)

var errSingleflightPanicked = errors.New("vector cache compute panicked")

type vectorCacheKey struct {
	channel string
	modelID string
	query   string
}

type vectorCacheEntry struct {
	key       vectorCacheKey
	val       pgvector.HalfVector
	expiresAt time.Time
}

type inflightEmbed struct {
	done chan struct{}
	val  pgvector.HalfVector
	err  error
}

// normalizeVectorCacheQuery applies Unicode NFC normalization and collapses whitespace runs.
func normalizeVectorCacheQuery(q string) string {
	return strings.Join(strings.Fields(norm.NFC.String(q)), " ")
}

func normalizeVectorCacheKey(key vectorCacheKey) vectorCacheKey {
	key.query = normalizeVectorCacheQuery(key.query)
	return key
}

// vectorCache is a concurrency-safe bounded LRU+TTL cache with singleflight deduplication
// for binary pgvector.HalfVector query embeddings.
type vectorCache struct {
	mu             sync.Mutex
	capacity       int
	ttl            time.Duration
	computeTimeout time.Duration
	nowFn          func() time.Time
	items          map[vectorCacheKey]*list.Element
	order          *list.List // front = MRU, back = LRU
	inflight       map[vectorCacheKey]*inflightEmbed
}

func newVectorCache(capacity int) *vectorCache {
	if capacity <= 0 {
		capacity = defaultVectorCacheCapacity
	}
	return &vectorCache{
		capacity:       capacity,
		ttl:            defaultVectorCacheTTL,
		computeTimeout: defaultVectorComputeTimeout,
		nowFn:          time.Now,
		items:          make(map[vectorCacheKey]*list.Element, min(capacity, 256)),
		order:          list.New(),
		inflight:       make(map[vectorCacheKey]*inflightEmbed),
	}
}

func (c *vectorCache) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *vectorCache) get(key vectorCacheKey) (pgvector.HalfVector, bool) {
	key = normalizeVectorCacheKey(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*vectorCacheEntry)
		if !entry.expiresAt.IsZero() && !c.now().Before(entry.expiresAt) {
			c.order.Remove(elem)
			delete(c.items, key)
			return pgvector.HalfVector{}, false
		}
		c.order.MoveToFront(elem)
		return entry.val, true
	}
	return pgvector.HalfVector{}, false
}

func (c *vectorCache) putLocked(key vectorCacheKey, val pgvector.HalfVector) {
	if len(val.Slice()) == 0 {
		return
	}
	var expiresAt time.Time
	if c.ttl > 0 {
		expiresAt = c.now().Add(c.ttl)
	}
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*vectorCacheEntry)
		entry.val = val
		entry.expiresAt = expiresAt
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&vectorCacheEntry{key: key, val: val, expiresAt: expiresAt})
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

func (c *vectorCache) put(key vectorCacheKey, val pgvector.HalfVector) {
	key = normalizeVectorCacheKey(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(key, val)
}

// getOrCompute returns a cached HalfVector or deduplicates concurrent callers for the same normalized key.
// Compute runs with a detached bounded timeout so leader cancellation never aborts shared GPU inference.
func (c *vectorCache) getOrCompute(
	ctx context.Context,
	key vectorCacheKey,
	compute func(context.Context) (pgvector.HalfVector, error),
) (pgvector.HalfVector, error) {
	key = normalizeVectorCacheKey(key)

	c.mu.Lock()
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*vectorCacheEntry)
		if !entry.expiresAt.IsZero() && !c.now().Before(entry.expiresAt) {
			c.order.Remove(elem)
			delete(c.items, key)
		} else {
			c.order.MoveToFront(elem)
			val := entry.val
			c.mu.Unlock()
			return val, nil
		}
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.val, call.err
		case <-ctx.Done():
			return pgvector.HalfVector{}, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return pgvector.HalfVector{}, err
	}

	call := &inflightEmbed{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	timeout := c.computeTimeout
	if timeout <= 0 {
		timeout = defaultVectorComputeTimeout
	}
	computeCtx, cancelCompute := context.WithTimeout(context.WithoutCancel(ctx), timeout)

	go func() {
		defer cancelCompute()
		var (
			val       pgvector.HalfVector
			err       error
			completed bool
		)
		defer func() {
			if r := recover(); r != nil {
				completed = false
			}
			c.mu.Lock()
			if completed {
				if err == nil && len(val.Slice()) > 0 {
					c.putLocked(key, val)
				}
				call.val = val
				call.err = err
			} else {
				call.err = errSingleflightPanicked
			}
			delete(c.inflight, key)
			close(call.done)
			c.mu.Unlock()
		}()
		val, err = compute(computeCtx)
		completed = true
	}()

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		return pgvector.HalfVector{}, ctx.Err()
	}
}
