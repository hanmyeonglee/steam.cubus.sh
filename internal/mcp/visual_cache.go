package mcp

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"steam.cubus.sh/internal/media"
)

const (
	defaultVisualCacheMaxBytes   = 32 * 1024 * 1024 // 32 MiB encoded JPEG cap
	defaultVisualCacheMaxEntries = 512
	defaultVisualCacheTTL        = 15 * time.Minute
)

var errVisualSingleflightPanicked = errors.New("visual cache compute panicked")

type visualCacheEntry struct {
	key       string
	img       media.PreparedImage
	size      int
	expiresAt time.Time
}

type inflightVisual struct {
	done         chan struct{}
	img          media.PreparedImage
	err          error
	leaderCtxErr error
}

// visualCache is a bounded byte+entry LRU+TTL cache with singleflight deduplication
// for decoded/resized Steam CDN visual assets.
type visualCache struct {
	mu         sync.Mutex
	maxBytes   int
	maxEntries int
	ttl        time.Duration
	nowFn      func() time.Time
	totalBytes int
	items      map[string]*list.Element
	order      *list.List // front = MRU, back = LRU
	inflight   map[string]*inflightVisual
}

func newVisualCache(maxBytes, maxEntries int, ttl time.Duration) *visualCache {
	if maxBytes <= 0 {
		maxBytes = defaultVisualCacheMaxBytes
	}
	if maxEntries <= 0 {
		maxEntries = defaultVisualCacheMaxEntries
	}
	if ttl <= 0 {
		ttl = defaultVisualCacheTTL
	}
	return &visualCache{
		maxBytes:   maxBytes,
		maxEntries: maxEntries,
		ttl:        ttl,
		nowFn:      time.Now,
		items:      make(map[string]*list.Element, min(maxEntries, 128)),
		order:      list.New(),
		inflight:   make(map[string]*inflightVisual),
	}
}

func (c *visualCache) removeLocked(elem *list.Element) {
	entry := elem.Value.(*visualCacheEntry)
	c.order.Remove(elem)
	delete(c.items, entry.key)
	c.totalBytes -= entry.size
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func (c *visualCache) getLocked(key string, now time.Time) (media.PreparedImage, bool) {
	elem, ok := c.items[key]
	if !ok {
		return media.PreparedImage{}, false
	}
	entry := elem.Value.(*visualCacheEntry)
	if !entry.expiresAt.After(now) {
		c.removeLocked(elem)
		return media.PreparedImage{}, false
	}
	c.order.MoveToFront(elem)
	return entry.img, true
}

func (c *visualCache) get(key string) (media.PreparedImage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(key, c.nowFn())
}

func (c *visualCache) putLocked(key string, img media.PreparedImage, now time.Time) {
	size := len(img.JPEGBytes)
	if size == 0 || size > c.maxBytes {
		return
	}
	// Trim bytes.Buffer spare capacity and isolate cached bytes from caller mutation.
	img.JPEGBytes = bytes.Clone(img.JPEGBytes)
	exp := now.Add(c.ttl)
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*visualCacheEntry)
		c.totalBytes += size - entry.size
		entry.img = img
		entry.size = size
		entry.expiresAt = exp
		c.order.MoveToFront(elem)
	} else {
		elem := c.order.PushFront(&visualCacheEntry{
			key:       key,
			img:       img,
			size:      size,
			expiresAt: exp,
		})
		c.items[key] = elem
		c.totalBytes += size
	}
	for len(c.items) > c.maxEntries || c.totalBytes > c.maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeLocked(oldest)
	}
}

// getOrCompute returns a cached image (fromCache=true) or deduplicates concurrent fetches for key.
func (c *visualCache) getOrCompute(
	ctx context.Context,
	key string,
	compute func(context.Context) (media.PreparedImage, error),
) (media.PreparedImage, bool, error) {
	for {
		c.mu.Lock()
		if img, ok := c.getLocked(key, c.nowFn()); ok {
			c.mu.Unlock()
			return img, true, nil
		}
		if call, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil && call.leaderCtxErr != nil && ctx.Err() == nil {
					continue
				}
				return call.img, call.err == nil, call.err
			case <-ctx.Done():
				return media.PreparedImage{}, false, ctx.Err()
			}
		}
		call := &inflightVisual{done: make(chan struct{})}
		c.inflight[key] = call
		c.mu.Unlock()

		var (
			img          media.PreparedImage
			err          error
			leaderCtxErr error
			completed    bool
		)
		func() {
			defer func() {
				c.mu.Lock()
				if completed {
					if err == nil && len(img.JPEGBytes) > 0 {
						c.putLocked(key, img, c.nowFn())
					}
					call.img = img
					call.err = err
					call.leaderCtxErr = leaderCtxErr
				} else {
					call.err = errVisualSingleflightPanicked
				}
				delete(c.inflight, key)
				close(call.done)
				c.mu.Unlock()
			}()
			img, err = compute(ctx)
			leaderCtxErr = ctx.Err()
			completed = true
		}()

		return img, false, err
	}
}
