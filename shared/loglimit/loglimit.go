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

// Package loglimit limits log messages that callers of a server can cause.
package loglimit

import (
	"log"
	"sync"
	"time"
)

const interval = time.Minute

// Log logs the first call of each kind, and then once a minute how many followed.
type Log struct {
	maxKinds int
	other    string

	mu sync.Mutex
	// counts has the calls since the last message. An entry is removed after a minute without calls.
	counts map[string]int
}

// New returns a Log that remembers up to maxKinds kinds of calls, to bound the memory and the number of
// messages. The calls of all further kinds count as the kind other.
func New(maxKinds int, other string) *Log {
	return &Log{maxKinds: maxKinds, other: other, counts: make(map[string]int)}
}

// Add logs the message if there was no call of this kind in the last minute. The kind is the end of the
// sentence "3 more calls in the last minute ...".
func (l *Log) Add(kind, message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.counts[kind]; !ok && len(l.counts) >= l.maxKinds {
		kind = l.other
	}
	if _, ok := l.counts[kind]; ok {
		l.counts[kind]++
		return
	}
	l.counts[kind] = 0
	log.Print(message)
	time.AfterFunc(interval, func() { l.logCount(kind) })
}

func (l *Log) logCount(kind string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := l.counts[kind]
	if count == 0 {
		delete(l.counts, kind)
		return
	}
	l.counts[kind] = 0
	log.Printf("%d more calls in the last minute %s", count, kind)
	time.AfterFunc(interval, func() { l.logCount(kind) })
}
