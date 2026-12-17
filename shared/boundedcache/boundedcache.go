// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package boundedcache has a cache with limits on the number and the cost of its entries.
package boundedcache

import (
	"container/list"
	"sync"
)

// Cache drops the entries that were not used for the longest time when one of its limits is exceeded. The last entry
// stays, whatever it costs.
type Cache[K comparable, V any] struct {
	maxEntries int
	maxCost    int64

	mu      sync.Mutex
	entries map[K]*list.Element
	// order has the entry that was used last at the end.
	order   *list.List
	cost    int64
	dropped int64
	onDrop  func(key K, value V)
}

type entry[K comparable, V any] struct {
	key   K
	value V
	cost  int64
}

// New creates a Cache. Without maxEntries, only the cost is limited.
func New[K comparable, V any](maxEntries int, maxCost int64) *Cache[K, V] {
	return &Cache[K, V]{maxEntries: maxEntries, maxCost: maxCost, entries: make(map[K]*list.Element), order: list.New()}
}

// OnDrop makes the cache call f for each entry that goes because of the limits. f runs while the cache is locked, so it
// must not use the cache.
func (c *Cache[K, V]) OnDrop(f func(key K, value V)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onDrop = f
}

// Get counts as a use of the entry.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		var none V
		return none, false
	}
	c.order.MoveToBack(e)
	return e.Value.(*entry[K, V]).value, true
}

// Add replaces an entry with the same key.
func (c *Cache[K, V]) Add(key K, value V, cost int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		c.remove(e)
	}
	c.entries[key] = c.order.PushBack(&entry[K, V]{key: key, value: value, cost: cost})
	c.cost += cost
	for c.order.Len() > 1 && (c.cost > c.maxCost || c.maxEntries > 0 && c.order.Len() > c.maxEntries) {
		e := c.order.Front()
		key := e.Value.(*entry[K, V]).key
		value := c.remove(e)
		c.dropped++
		if c.onDrop != nil {
			c.onDrop(key, value)
		}
	}
}

// Remove returns the value of the entry that it removed.
func (c *Cache[K, V]) Remove(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		var none V
		return none, false
	}
	return c.remove(e), true
}

func (c *Cache[K, V]) remove(e *list.Element) V {
	removed := c.order.Remove(e).(*entry[K, V])
	delete(c.entries, removed.key)
	c.cost -= removed.cost
	return removed.value
}

// Clear removes all entries.
func (c *Cache[K, V]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	c.order.Init()
	c.cost = 0
}

// Dropped returns how many entries went because of the limits.
func (c *Cache[K, V]) Dropped() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}
