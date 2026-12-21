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

package loglimit

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// logBuffer can be read while a timer logs.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		var logs logBuffer
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		count := func(s string) int { return strings.Count(logs.String(), s) }
		tick := func() {
			time.Sleep(interval)
			synctest.Wait()
		}

		l := New(3, "of others")
		kinds := func() int {
			l.mu.Lock()
			defer l.mu.Unlock()
			return len(l.counts)
		}
		for i := range 100 {
			l.Add("of kim", fmt.Sprintf("kim called %d", i))
		}
		require.Equal(1, count("kim called"))
		for i := range 100 {
			l.Add(fmt.Sprintf("of user%d", i), "someone called")
		}
		require.Equal(4, kinds())
		require.Equal(3, count("someone called"), "two users with an entry of their own, and the others")

		tick()
		require.Equal(1, count("99 more calls in the last minute of kim"))
		require.Equal(1, count("97 more calls in the last minute of others"))
		tick()
		require.Zero(kinds())
		l.Add("of kim", "kim called again")
		require.Equal(1, count("kim called again"))
		tick()
	})
}
