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

package tlsconf

import (
	"crypto/tls"
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	// reloadInterval is the minimum time between two reads of the same file.
	reloadInterval = time.Minute
	// loadTimeout is how long a connection waits for a file before it uses the previous value.
	loadTimeout = 2 * time.Second
	// expiryLogInterval limits the logging of a certificate that is about to expire.
	expiryLogInterval = 24 * time.Hour
)

// reloader keeps a value that is loaded from files. It loads the value again when it is used, so
// there is nothing to close.
type reloader[T any] struct {
	name string
	load func() (T, error)
	now  func() time.Time

	mu      sync.Mutex
	value   T
	loaded  time.Time
	loading bool
	lastErr string
}

func newReloader[T any](name string, load func() (T, error)) (*reloader[T], error) {
	value, err := load()
	if err != nil {
		return nil, err
	}
	return &reloader[T]{name: name, load: load, now: time.Now, value: value, loaded: time.Now()}, nil
}

// get returns the current value. If the files can't be loaded, that is the last good one.
func (r *reloader[T]) get() T {
	r.mu.Lock()
	due := !r.loading && r.now().Sub(r.loaded) >= reloadInterval
	if due {
		r.loading = true
		r.loaded = r.now()
	}
	r.mu.Unlock()

	if due {
		// A file system that hangs must not block the connection.
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.reload()
		}()
		select {
		case <-done:
		case <-time.After(loadTimeout):
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return r.value
}

func (r *reloader[T]) reload() {
	value, err := r.load()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.loading = false
	if err != nil {
		// Once per problem, not once per minute.
		if msg := err.Error(); msg != r.lastErr {
			log.Printf("WARNING: failed to reload %s, still using the previous one: %s", r.name, msg)
			r.lastErr = msg
		}
		return
	}
	if r.lastErr != "" {
		log.Printf("Reloaded %s", r.name)
		r.lastErr = ""
	}
	r.value = value
}

// fileCert is a certificate and key that are loaded from files.
type fileCert struct {
	*reloader[*tls.Certificate]
	file string

	logMu   sync.Mutex
	lastMsg string
	lastLog time.Time
}

func newFileCert(certFile, keyFile string) (*fileCert, error) {
	r, err := newReloader(fmt.Sprintf("TLS certificate %s", certFile), func() (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		return &cert, nil
	})
	if err != nil {
		return nil, err
	}
	c := &fileCert{reloader: r, file: certFile}
	c.logExpiry(r.value)
	return c, nil
}

func (c *fileCert) get() *tls.Certificate {
	cert := c.reloader.get()
	c.logExpiry(cert)
	return cert
}

// logExpiry logs a certificate that has expired or has less than a quarter of its lifetime left.
// Tools that renew certificates usually do so with a third left.
func (c *fileCert) logExpiry(cert *tls.Certificate) {
	leaf := cert.Leaf
	if leaf == nil {
		return
	}
	now := c.now()
	left := leaf.NotAfter.Sub(now)
	if left >= leaf.NotAfter.Sub(leaf.NotBefore)/4 {
		return
	}

	msg := fmt.Sprintf("TLS certificate %s expires at %s", c.file, leaf.NotAfter.Format(time.RFC3339))
	if left <= 0 {
		msg = fmt.Sprintf("TLS certificate %s expired at %s, clients that verify it can't connect", c.file, leaf.NotAfter.Format(time.RFC3339))
	}

	c.logMu.Lock()
	defer c.logMu.Unlock()
	if msg == c.lastMsg && now.Sub(c.lastLog) < expiryLogInterval {
		return
	}
	c.lastMsg, c.lastLog = msg, now
	log.Printf("WARNING: %s", msg)
}
