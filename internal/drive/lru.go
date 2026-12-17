package drive

import (
	"container/list"
	"sync"
)

type lruEntry[K comparable, V any] struct {
	key K
	val V
}

// lruCache is a bounded concurrency-safe LRU cache. When full, inserting a new key
// evicts only the single least-recently-used entry instead of clearing the entire map.
type lruCache[K comparable, V any] struct {
	mu   sync.Mutex
	m    map[K]*list.Element
	list list.List
}

func (c *lruCache[K, V]) get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		c.list.MoveToFront(el)
		return el.Value.(lruEntry[K, V]).val, true
	}
	var zero V
	return zero, false
}

// getValid returns k's value if present and valid(v) is true; an invalid entry is removed.
func (c *lruCache[K, V]) getValid(k K, valid func(V) bool) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		v := el.Value.(lruEntry[K, V]).val
		if !valid(v) {
			c.list.Remove(el)
			delete(c.m, k)
			var zero V
			return zero, false
		}
		c.list.MoveToFront(el)
		return v, true
	}
	var zero V
	return zero, false
}

func (c *lruCache[K, V]) put(k K, v V, cap int) {
	if cap <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[K]*list.Element)
	}
	if el, ok := c.m[k]; ok {
		el.Value = lruEntry[K, V]{key: k, val: v}
		c.list.MoveToFront(el)
		return
	}
	for len(c.m) >= cap {
		back := c.list.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(lruEntry[K, V])
		c.list.Remove(back)
		delete(c.m, evicted.key)
	}
	c.m[k] = c.list.PushFront(lruEntry[K, V]{key: k, val: v})
}

func (c *lruCache[K, V]) delete(k K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		c.list.Remove(el)
		delete(c.m, k)
	}
}

func (c *lruCache[K, V]) forEachMut(fn func(V) V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.list.Front(); el != nil; el = el.Next() {
		e := el.Value.(lruEntry[K, V])
		e.val = fn(e.val)
		el.Value = e
	}
}

func (c *lruCache[K, V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}
