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

package boundedcache

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func requireKeys(t *testing.T, c *Cache[string, int], want ...string) {
	t.Helper()
	got := make([]string, 0, len(c.entries))
	for e := c.order.Front(); e != nil; e = e.Next() {
		got = append(got, e.Value.(*entry[string, int]).key)
	}
	require.Equal(t, want, got)
	require.Len(t, c.entries, len(want))
}

func TestCache_Cost(t *testing.T) {
	c := New[string, int](0, 10)
	c.Add("a", 1, 4)
	c.Add("b", 2, 4)
	got, ok := c.Get("a")
	require.True(t, ok)
	require.Equal(t, 1, got)
	c.Add("c", 3, 4)
	requireKeys(t, c, "a", "c")
	require.Equal(t, int64(1), c.Dropped())
	_, ok = c.Get("b")
	require.False(t, ok)

	c.Add("a", 4, 1)
	requireKeys(t, c, "c", "a")
	require.Equal(t, int64(5), c.cost)
	require.Equal(t, int64(1), c.Dropped())

	// An entry above the limit stays until the next one comes.
	c.Add("large", 5, 100)
	requireKeys(t, c, "large")
	require.Equal(t, int64(100), c.cost)
	c.Add("d", 6, 1)
	requireKeys(t, c, "d")
	require.Equal(t, int64(1), c.cost)
	require.Equal(t, int64(4), c.Dropped())
}

func TestCache_Entries(t *testing.T) {
	c := New[string, int](2, 10)
	for i, key := range []string{"a", "b", "c"} {
		c.Add(key, i, 0)
	}
	requireKeys(t, c, "b", "c")
	require.Equal(t, int64(1), c.Dropped())
}

func TestCache_Remove(t *testing.T) {
	c := New[string, int](0, 10)
	c.Add("a", 1, 4)
	c.Add("b", 2, 4)
	got, ok := c.Remove("a")
	require.True(t, ok)
	require.Equal(t, 1, got)
	_, ok = c.Remove("a")
	require.False(t, ok)
	requireKeys(t, c, "b")
	require.Equal(t, int64(4), c.cost)

	c.Clear()
	require.Empty(t, c.entries)
	require.Zero(t, c.order.Len())
	require.Zero(t, c.cost)
	require.Zero(t, c.Dropped())
}

func TestCache_OnDrop(t *testing.T) {
	c := New[string, int](0, 10)
	dropped := map[string]int{}
	c.OnDrop(func(key string, value int) { dropped[key] = value })
	c.Add("a", 1, 4)
	c.Add("b", 2, 4)
	// Neither a replaced nor a removed entry counts as dropped.
	c.Add("a", 3, 4)
	_, ok := c.Remove("b")
	require.True(t, ok)
	require.Empty(t, dropped)

	c.Add("c", 4, 4)
	c.Add("d", 5, 4)
	require.Equal(t, map[string]int{"a": 3}, dropped)
	requireKeys(t, c, "c", "d")
}
