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

	"github.com/google/abfs/shared/reload"
)

// expiryLogInterval limits the logging of a certificate that is about to expire.
const expiryLogInterval = 24 * time.Hour

// fileCert is a certificate and key that are loaded from files.
type fileCert struct {
	*reload.Reloader[*tls.Certificate]
	file string

	logMu   sync.Mutex
	lastMsg string
	lastLog time.Time
}

func newFileCert(certFile, keyFile string) (*fileCert, error) {
	r, err := reload.New(fmt.Sprintf("TLS certificate %s", certFile), func() (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		return &cert, nil
	})
	if err != nil {
		return nil, err
	}
	c := &fileCert{Reloader: r, file: certFile}
	c.logExpiry(r.Get())
	return c, nil
}

func (c *fileCert) get() *tls.Certificate {
	cert := c.Get()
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
	now := c.Now()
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
