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

package reload

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReloaderHangingLoad(t *testing.T) {
	require := require.New(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	loads := 0
	r, err := New("test", func() (int, error) {
		loads++
		return loads, nil
	})
	require.NoError(err)
	unblock := make(chan struct{})
	r.load = func() (int, error) {
		loads++
		<-unblock
		return loads, nil
	}
	now := time.Now()
	r.Now = func() time.Time { return now }

	now = now.Add(Interval)
	start := time.Now()
	require.Equal(1, r.Get())
	require.Less(time.Since(start), 5*loadTimeout)
	// The first load still hangs, so there is no second one and no wait.
	now = now.Add(Interval)
	start = time.Now()
	require.Equal(1, r.Get())
	require.Less(time.Since(start), loadTimeout)
	require.Equal(1, strings.Count(logs.String(), "WARNING: failed to reload test, still using the previous one: reading it takes more than 2s"))

	close(unblock)
	require.Eventually(func() bool { return r.Get() > 1 }, 10*time.Second, time.Millisecond)
	require.Contains(logs.String(), "Reloaded test")
}
