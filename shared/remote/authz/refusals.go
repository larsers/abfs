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

package authz

import (
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	refusalLogInterval = time.Minute
	// maxRefusalKeys bounds the memory, because anyone with a Google account can be refused.
	maxRefusalKeys = 1000
)

// refusalLog logs the first refused call of a user, and then once a minute how many followed. One
// build can send 100,000 cache entries that its user may not write.
type refusalLog struct {
	mu sync.Mutex
	// counts has the calls since the last message. An entry is removed after a minute without calls.
	counts map[refusalKey]int
}

type refusalKey struct {
	email, needs string
}

// otherRefusals counts the calls for which there is no room in the map.
var otherRefusals = refusalKey{"another user", "a role"}

func (l *refusalLog) add(caller Caller, needs string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := refusalKey{caller.Email, needs}
	if _, ok := l.counts[key]; !ok && len(l.counts) >= maxRefusalKeys {
		key = otherRefusals
	}
	if _, ok := l.counts[key]; ok {
		l.counts[key]++
		return
	}
	l.counts[key] = 0
	domain := "the token has no hosted domain"
	if caller.HostedDomain != "" {
		domain = fmt.Sprintf("the hosted domain of the token is %q", caller.HostedDomain)
	}
	if caller.Audit {
		log.Printf("Would refuse without audit: true: %v (%s)", err, domain)
	} else {
		log.Printf("Refused: %v (%s)", err, domain)
	}
	time.AfterFunc(refusalLogInterval, func() { l.logCount(key) })
}

func (l *refusalLog) logCount(key refusalKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := l.counts[key]
	if count == 0 {
		delete(l.counts, key)
		return
	}
	l.counts[key] = 0
	log.Printf("%d more calls in the last minute for which %s needs %s", count, key.email, key.needs)
	time.AfterFunc(refusalLogInterval, func() { l.logCount(key) })
}
