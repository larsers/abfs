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

// Package reload keeps values that are loaded from files up to date without a restart.
package reload

import (
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	// Interval is the minimum time between two reads of the same file.
	Interval = time.Minute
	// loadTimeout is how long a caller waits for a file before it uses the previous value.
	loadTimeout = 2 * time.Second
)

// Reloader keeps a value that is loaded from files. It loads the value again when it is used, so
// there is nothing to close.
type Reloader[T any] struct {
	name string
	load func() (T, error)
	// Now returns the time. Tests can replace it.
	Now func() time.Time

	mu      sync.Mutex
	value   T
	loaded  time.Time
	loading bool
	lastErr string
}

// New loads the value, and returns the error if that fails. The name is for log messages.
func New[T any](name string, load func() (T, error)) (*Reloader[T], error) {
	value, err := load()
	if err != nil {
		return nil, err
	}
	return &Reloader[T]{name: name, load: load, Now: time.Now, value: value, loaded: time.Now()}, nil
}

// Get returns the current value. If the files can't be loaded, that is the last good one.
func (r *Reloader[T]) Get() T {
	r.mu.Lock()
	due := !r.loading && r.Now().Sub(r.loaded) >= Interval
	if due {
		r.loading = true
		r.loaded = r.Now()
	}
	r.mu.Unlock()

	if due {
		// A file system that hangs must not block the caller.
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.reload()
		}()
		select {
		case <-done:
		case <-time.After(loadTimeout):
			r.logSlow()
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return r.value
}

// logSlow warns about a load that is still running. There is no other one until it ends.
func (r *Reloader[T]) logSlow() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loading {
		r.logProblem(fmt.Sprintf("reading it takes more than %v", loadTimeout))
	}
}

// logProblem logs once per problem, not once per minute. The caller holds the lock.
func (r *Reloader[T]) logProblem(msg string) {
	if msg != r.lastErr {
		log.Printf("WARNING: failed to reload %s, still using the previous one: %s", r.name, msg)
		r.lastErr = msg
	}
}

func (r *Reloader[T]) reload() {
	value, err := r.load()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.loading = false
	if err != nil {
		r.logProblem(err.Error())
		return
	}
	if r.lastErr != "" {
		log.Printf("Reloaded %s", r.name)
		r.lastErr = ""
	}
	r.value = value
}
